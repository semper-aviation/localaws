'use strict'
// localaws Node.js runtime client. It does what the managed nodejs runtime
// does inside Lambda: load the handler once, then loop on the Runtime API
// (next -> handler -> response/error). One process is one warm execution
// environment; localaws restarts it after a crash, a timeout or a rebuild.
//
// It follows aws-lambda-nodejs-runtime-interface-client: the nodejs22.x
// branch (Runtime.js, CallbackContext.js) up to Node 22, the nodejs24.x branch
// (handlers are awaited, callbacks are gone) from Node 24.

const fs = require('node:fs')
const http = require('node:http')
const path = require('node:path')
const util = require('node:util')
const { pathToFileURL } = require('node:url')

const runtimeAPI = process.env.AWS_LAMBDA_RUNTIME_API
const HOST = runtimeAPI.slice(0, runtimeAPI.lastIndexOf(':'))
const PORT = Number(runtimeAPI.slice(runtimeAPI.lastIndexOf(':') + 1))
const BASE = '/2018-06-01/runtime'

// The managed runtime to behave like: the running Node's, unless
// LOCALAWS_LAMBDA_RUNTIME (nodejs22.x, nodejs24.x) names another.
const RUNTIME_MAJOR = Number(
  /^nodejs(\d+)\.x$/.exec(process.env.LOCALAWS_LAMBDA_RUNTIME || '')?.[1] ?? process.versions.node.split('.')[0],
)
const AWAIT_ONLY = RUNTIME_MAJOR >= 24

// Set by the managed runtime, so it names the runtime being emulated.
process.env.AWS_EXECUTION_ENV = `AWS_Lambda_nodejs${RUNTIME_MAJOR}.x`

// node:http rather than fetch: fetch gives up on a response after undici's
// 300 s headersTimeout, and the long poll for the next event waits as long as
// the environment sits idle. Idle keep-alive sockets are unref'd, so they don't
// stop the event loop from emptying.
const agent = new http.Agent({ keepAlive: true })

const call = (method, suffix, body, headers = {}) =>
  new Promise((resolve, reject) => {
    const req = http.request({ host: HOST, port: PORT, path: BASE + suffix, method, agent, headers }, res => {
      const chunks = []
      res.on('data', chunk => chunks.push(chunk))
      res.on('end', () => resolve({ headers: res.headers, body: Buffer.concat(chunks).toString('utf8') }))
      res.on('error', reject)
    })
    req.on('error', reject)
    req.end(body)
  })

// The intercept preload, when loaded, reports what the handler sent out;
// the environment may be frozen right after the answer, so that goes first.
const flushEgress = () => {
  const flush = globalThis[Symbol.for('localaws.intercept.flush')]
  return typeof flush === 'function' ? flush() : Promise.resolve()
}

// Before answering an invocation, a mark on stdout and stderr tells localaws
// that the lines ahead of it belong to this invocation. The writes taken here,
// before the handler loads, reach the pipes whatever the handler does to
// process.stdout.
const writeOut = process.stdout.write.bind(process.stdout)
const writeErr = process.stderr.write.bind(process.stderr)
const markLogs = suffix => {
  const id = /^\/invocation\/([^/]+)\//.exec(suffix)?.[1]
  if (!id) return Promise.resolve()
  const line = `\x1elocalaws:logged ${id}\n`
  const write = w => new Promise(resolve => w(line, () => resolve()))
  return Promise.all([write(writeOut), write(writeErr)])
}

const post = (suffix, body, headers = {}) =>
  flushEgress().then(() => markLogs(suffix)).then(() => call('POST', suffix, body, {
    'content-type': 'application/json',
    'content-length': Buffer.byteLength(body),
    ...headers,
  }))

const isErrorLike = value =>
  Boolean(value) &&
  typeof value.name === 'string' &&
  typeof value.message === 'string' &&
  typeof value.stack === 'string' &&
  value.name !== '' &&
  value.message !== '' &&
  value.stack !== ''

// Lambda's error shape: errorType, errorMessage, trace. String() rather than
// JSON.stringify, so a cyclic object can't take the runtime down.
const errorPayload = error => {
  const clean = s => s?.replaceAll('\x7F', '%7F')
  try {
    if (util.types.isNativeError(error) || isErrorLike(error)) {
      return {
        errorType: clean(error.name),
        errorMessage: clean(error.message),
        trace: typeof error.stack === 'string' ? clean(error.stack).split('\n') : [],
      }
    }
    return { errorType: typeof error, errorMessage: String(error), trace: [] }
  } catch {
    return {
      errorType: 'handled',
      errorMessage:
        'callback called with Error argument, but there was a problem while retrieving one or more of its message, name, and stack',
      trace: [],
    }
  }
}

const reportError = (suffix, error) => {
  const payload = errorPayload(error)
  const headers = {}
  // A header value must be printable ASCII; the body carries the type anyway.
  if (/^[\x20-\x7e]+$/.test(String(payload.errorType))) {
    headers['lambda-runtime-function-error-type'] = payload.errorType
  }
  return post(suffix, JSON.stringify(payload), headers)
}

const runtimeError = (name, message) => {
  const error = new Error(message)
  error.name = name
  return error
}

const postResponse = (requestId, result) => {
  let body
  try {
    body = JSON.stringify(result === undefined ? null : result) ?? 'null'
  } catch {
    const error = runtimeError(AWAIT_ONLY ? 'Runtime.JSONStringifyError' : 'Error', 'Unable to stringify response body')
    return reportError(`/invocation/${requestId}/error`, error)
  }
  return post(`/invocation/${requestId}/response`, body)
}

// Where an uncaught error is reported: the init error until the first event,
// then the latest invocation, as the managed runtime does.
let errorTarget = '/init/error'
let crashing = false

const crash = (label, error, exitCode) => {
  console.error(`${label}:`, error)
  if (crashing) return
  crashing = true
  reportError(errorTarget, error)
    .catch(() => {})
    .finally(() => process.exit(exitCode))
}

process.on('uncaughtException', error => crash('Uncaught Exception', error, 129))
process.on('unhandledRejection', reason => {
  let message = ''
  try {
    message = String(reason ?? '')
  } catch {}
  crash('Unhandled Promise Rejection', runtimeError('Runtime.UnhandledPromiseRejection', message), 128)
})

// The single beforeExit hook: the callback model answers some invocations only
// once the event loop has emptied. It can empty only between the handler and
// the next /next request, since a pending request keeps the loop alive.
const noop = () => {}
let onBeforeExit = noop
process.on('beforeExit', () => onBeforeExit())

const isFile = file => {
  try {
    return fs.statSync(file).isFile()
  } catch {
    return false
  }
}

// nodejs22.x reads a .js file as an ES module when the nearest package.json
// says "type": "module" (stopping at node_modules).
const typeModule = file => {
  for (let dir = path.dirname(file); ; dir = path.dirname(dir)) {
    if (dir.endsWith(`${path.sep}node_modules`)) return false
    const pj = path.join(dir, 'package.json')
    if (fs.existsSync(pj)) {
      try {
        return JSON.parse(fs.readFileSync(pj, 'utf8'))?.type === 'module'
      } catch {
        return false
      }
    }
    if (dir === path.dirname(dir)) return false
  }
}

const importFile = file => import(pathToFileURL(file).href)

// require() refuses an ES module it can't load synchronously: ERR_REQUIRE_ESM,
// or ERR_REQUIRE_ASYNC_MODULE (Node >= 22.12) for one with top-level await.
// The managed runtime would fail here; localaws imports it instead.
const requireOrImport = async file => {
  try {
    return require(file)
  } catch (error) {
    if (error && (error.code === 'ERR_REQUIRE_ESM' || error.code === 'ERR_REQUIRE_ASYNC_MODULE')) {
      return importFile(file)
    }
    throw error
  }
}

const loadModule = async (taskRoot, moduleName) => {
  const base = path.resolve(taskRoot, moduleName)
  if (AWAIT_ONLY) {
    for (const extension of ['', '.js', '.mjs', '.cjs']) {
      if (isFile(base + extension)) return importFile(base + extension)
    }
  } else {
    if (isFile(base)) return requireOrImport(base)
    if (isFile(`${base}.js`)) return typeModule(`${base}.js`) ? importFile(`${base}.js`) : requireOrImport(`${base}.js`)
    if (isFile(`${base}.mjs`)) return importFile(`${base}.mjs`)
    if (isFile(`${base}.cjs`)) return require(`${base}.cjs`)
  }
  return require(require.resolve(moduleName, { paths: [taskRoot] }))
}

const loadHandler = async () => {
  const spec = process.env._HANDLER
  const dot = spec.lastIndexOf('.')
  if (dot < 0) throw runtimeError('Runtime.MalformedHandlerName', `Bad handler ${spec}: expected <module>.<export>`)
  let loaded
  try {
    loaded = await loadModule(process.env.LAMBDA_TASK_ROOT, spec.slice(0, dot))
  } catch (error) {
    if (error instanceof SyntaxError) {
      const wrapped = runtimeError('Runtime.UserCodeSyntaxError', String(error))
      wrapped.stack = error.stack
      throw wrapped
    }
    if (error && error.code === 'MODULE_NOT_FOUND') throw runtimeError('Runtime.ImportModuleError', String(error))
    throw error
  }
  const handler = loaded?.[spec.slice(dot + 1)]
  if (!handler) throw runtimeError('Runtime.HandlerNotFound', `${spec} is undefined or not exported`)
  if (typeof handler !== 'function') throw runtimeError('Runtime.HandlerNotFound', `${spec} is not a function`)
  if (AWAIT_ONLY && handler.length >= 3) {
    throw runtimeError(
      'Runtime.CallbackHandlerDeprecated',
      `ERROR: AWS Lambda has removed support for callback-based function handlers starting with Node.js 24. You need to modify this function to use a supported handler signature to use Node.js 24 or later. For more information see https://docs.aws.amazon.com/lambda/latest/dg/nodejs-handler.html.`,
    )
  }
  return handler
}

const nextInvocation = async () => {
  const next = await call('GET', '/invocation/next')
  const h = next.headers
  const requestId = h['lambda-runtime-aws-request-id']
  const deadline = Number(h['lambda-runtime-deadline-ms'])
  errorTarget = `/invocation/${requestId}/error`
  // Changes with each invocation, as in Lambda.
  if (h['lambda-runtime-trace-id']) process.env._X_AMZN_TRACE_ID = h['lambda-runtime-trace-id']
  else delete process.env._X_AMZN_TRACE_ID
  const clientContext = h['lambda-runtime-client-context']
  const identity = h['lambda-runtime-cognito-identity']
  return {
    requestId,
    body: next.body,
    environment: {
      functionName: process.env.AWS_LAMBDA_FUNCTION_NAME,
      functionVersion: process.env.AWS_LAMBDA_FUNCTION_VERSION,
      invokedFunctionArn: h['lambda-runtime-invoked-function-arn'],
      memoryLimitInMB: process.env.AWS_LAMBDA_FUNCTION_MEMORY_SIZE,
      awsRequestId: requestId,
      logGroupName: process.env.AWS_LAMBDA_LOG_GROUP_NAME,
      logStreamName: process.env.AWS_LAMBDA_LOG_STREAM_NAME,
      clientContext: clientContext ? JSON.parse(clientContext) : undefined,
      identity: identity ? JSON.parse(identity) : undefined,
      getRemainingTimeInMillis: () => Math.max(0, deadline - Date.now()),
    },
  }
}

const fatal = error => crash('Unexpected Top Level Error', error, 129)

let handler
let handlerIsAsync = false

// --- nodejs22.x and earlier: the callback model (CallbackContext.js).

const scheduleIteration = () => setImmediate(() => handleOnce().catch(fatal))

const callbackContext = requestId => {
  let waitForEmptyEventLoop = true
  let completed = false
  let finished = false
  // Answers once; a second answer (a late error after a null response from
  // the beforeExit hook, say) would start a second /next loop.
  const respond = send => {
    if (completed) {
      console.error('Invocation has already been reported as done. Cannot call complete more than once per invocation.')
      return
    }
    completed = true
    send().then(scheduleIteration, fatal)
  }
  const complete = result => respond(() => postResponse(requestId, result))
  const postError = error => respond(() => reportError(`/invocation/${requestId}/error`, error))
  const callback = (error, result) => {
    onBeforeExit = noop
    if (error !== undefined && error !== null) postError(error)
    else if (!waitForEmptyEventLoop) complete(result)
    else onBeforeExit = () => setImmediate(() => complete(result))
  }
  const done = (error, result) => {
    onBeforeExit = noop
    if (error !== undefined && error !== null) postError(error)
    else complete(result)
  }
  // Only the first of callback/succeed/fail/done counts.
  const firstOnly =
    fn =>
    (...args) => {
      if (!finished) {
        fn(...args)
        finished = true
      }
    }
  const context = {
    get callbackWaitsForEmptyEventLoop() {
      return waitForEmptyEventLoop
    },
    set callbackWaitsForEmptyEventLoop(value) {
      waitForEmptyEventLoop = value
    },
    succeed: firstOnly(result => done(null, result)),
    fail: firstOnly(error => (error === undefined || error === null ? done('handled') : done(error, null))),
    done: firstOnly(done),
  }
  return { callback: firstOnly(callback), context, markCompleted: () => (completed = true) }
}

const handleOnce = async () => {
  const { requestId, body, environment } = await nextInvocation()
  const { callback, context, markCompleted } = callbackContext(requestId)
  // The handler never answered and the event loop is empty: an async handler
  // fails with Runtime.NodejsExit, any other succeeds with null. A plain
  // function's return value is ignored, as in Lambda.
  // https://docs.aws.amazon.com/lambda/latest/dg/troubleshooting-invocation.html#troubleshooting-invocation-nodejs-exit
  onBeforeExit = () => {
    onBeforeExit = noop
    markCompleted()
    if (handlerIsAsync) {
      const error = runtimeError(
        'Runtime.NodejsExit',
        'The Lambda runtime client detected an unexpected Node.js exit code. This is most commonly caused by a Promise that was never settled. For more information, see https://nodejs.org/docs/latest/api/process.html#exit-codes',
      )
      console.error(`${error.name}:`, error.message)
      reportError(`/invocation/${requestId}/error`, error).then(scheduleIteration, fatal)
    } else {
      postResponse(requestId, null).then(scheduleIteration, fatal)
    }
  }
  try {
    const result = handler(JSON.parse(body), Object.assign(context, environment), callback)
    if (result && typeof result.then === 'function') {
      result.then(context.succeed, context.fail).catch(context.fail)
    }
  } catch (error) {
    callback(error)
  }
}

// --- nodejs24.x and later: the handler's promise is the answer.

const runAwaitOnly = async () => {
  for (;;) {
    const { requestId, body, environment } = await nextInvocation()
    let outcome
    try {
      outcome = { result: await handler(JSON.parse(body), environment) }
    } catch (error) {
      outcome = { error }
    }
    await new Promise(resolve => setImmediate(resolve))
    if ('error' in outcome) await reportError(`/invocation/${requestId}/error`, outcome.error)
    else await postResponse(requestId, outcome.result)
  }
}

const main = async () => {
  try {
    handler = await loadHandler()
  } catch (error) {
    console.error('INIT failed:', error)
    await reportError('/init/error', error)
    process.exit(1)
  }
  if (AWAIT_ONLY) return runAwaitOnly()
  handlerIsAsync = handler.constructor?.name === 'AsyncFunction'
  if (handler.length >= 3 && !handlerIsAsync && process.env.AWS_LAMBDA_NODEJS_DISABLE_CALLBACK_WARNING === undefined) {
    console.warn(
      'This handler takes a callback; the nodejs24.x runtime no longer supports callback-based handlers (set AWS_LAMBDA_NODEJS_DISABLE_CALLBACK_WARNING to hide this warning).',
    )
  }
  scheduleIteration()
}

main().catch(fatal)
