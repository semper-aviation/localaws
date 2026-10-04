'use strict'
// localaws Node.js runtime client. It does what the managed nodejs runtime
// does inside Lambda: load the handler once, then loop on the Runtime API
// (next -> handler -> response/error). One process is one warm execution
// environment; localaws restarts it after a crash, a timeout or a rebuild.

const path = require('node:path')
const { pathToFileURL } = require('node:url')

const RUNTIME = `http://${process.env.AWS_LAMBDA_RUNTIME_API}/2018-06-01/runtime`
let currentRequestId = null

const post = (suffix, body, headers = {}) =>
  fetch(`${RUNTIME}${suffix}`, {
    method: 'POST',
    headers: { 'content-type': 'application/json', ...headers },
    body,
  })

const errorPayload = error => {
  if (error instanceof Error) {
    return {
      errorType: error.name || 'Error',
      errorMessage: error.message,
      stackTrace: (error.stack || '')
        .split('\n')
        .slice(1)
        .map(line => line.trim()),
    }
  }
  return {
    errorType: typeof error,
    errorMessage: typeof error === 'string' ? error : JSON.stringify(error),
    stackTrace: [],
  }
}

const reportError = async (suffix, error, type) => {
  const payload = errorPayload(error)
  if (type) payload.errorType = type
  await post(suffix, JSON.stringify(payload), {
    'lambda-runtime-function-error-type': payload.errorType,
  })
}

const loadHandler = async () => {
  const spec = process.env._HANDLER
  const dot = spec.lastIndexOf('.')
  if (dot < 0) {
    const error = new Error(`Bad handler ${spec}: expected <module>.<export>`)
    error.name = 'Runtime.MalformedHandlerName'
    throw error
  }
  const modulePath = path.resolve(process.env.LAMBDA_TASK_ROOT, spec.slice(0, dot))
  const exportName = spec.slice(dot + 1)
  let loaded
  try {
    loaded = require(modulePath)
  } catch (error) {
    if (error && error.code === 'ERR_REQUIRE_ESM') {
      loaded = await import(pathToFileURL(require.resolve(modulePath)).href)
    } else {
      if (error && error.code === 'MODULE_NOT_FOUND' && String(error.message).includes(modulePath)) {
        error.name = 'Runtime.ImportModuleError'
      }
      throw error
    }
  }
  const handler = loaded[exportName]
  if (typeof handler !== 'function') {
    const error = new Error(`${spec} is undefined or not exported`)
    error.name = 'Runtime.HandlerNotFound'
    throw error
  }
  return handler
}

// Supports async handlers, callback handlers and context.succeed/fail/done.
const runHandler = (handler, event, context) =>
  new Promise((resolve, reject) => {
    let settled = false
    const callback = (error, result) => {
      if (settled) return
      settled = true
      if (error !== null && error !== undefined) reject(error)
      else resolve(result)
    }
    context.done = callback
    context.succeed = result => callback(null, result)
    context.fail = error => callback(error ?? new Error('handled'))
    try {
      const returned = handler(event, context, callback)
      if (returned && typeof returned.then === 'function') {
        returned.then(result => callback(null, result), callback)
      } else if (handler.length < 3) {
        callback(null, returned)
      }
    } catch (error) {
      callback(error)
    }
  })

const crash = async (error, type) => {
  try {
    if (currentRequestId) {
      await reportError(`/invocation/${currentRequestId}/error`, error, type)
    }
  } finally {
    console.error(`${type}:`, error)
    process.exit(129)
  }
}

process.on('uncaughtException', error => crash(error, 'Runtime.UncaughtException'))
process.on('unhandledRejection', error => crash(error, 'Runtime.UnhandledPromiseRejection'))

const main = async () => {
  let handler
  try {
    handler = await loadHandler()
  } catch (error) {
    console.error('INIT failed:', error)
    await reportError('/init/error', error)
    process.exit(1)
  }

  for (;;) {
    const next = await fetch(`${RUNTIME}/invocation/next`)
    const requestId = next.headers.get('lambda-runtime-aws-request-id')
    const deadline = Number(next.headers.get('lambda-runtime-deadline-ms'))
    const raw = await next.text()
    currentRequestId = requestId

    const clientContext = next.headers.get('lambda-runtime-client-context')
    const context = {
      callbackWaitsForEmptyEventLoop: true,
      functionName: process.env.AWS_LAMBDA_FUNCTION_NAME,
      functionVersion: process.env.AWS_LAMBDA_FUNCTION_VERSION,
      invokedFunctionArn: next.headers.get('lambda-runtime-invoked-function-arn'),
      memoryLimitInMB: process.env.AWS_LAMBDA_FUNCTION_MEMORY_SIZE,
      awsRequestId: requestId,
      logGroupName: process.env.AWS_LAMBDA_LOG_GROUP_NAME,
      logStreamName: process.env.AWS_LAMBDA_LOG_STREAM_NAME,
      clientContext: clientContext ? JSON.parse(clientContext) : undefined,
      identity: undefined,
      getRemainingTimeInMillis: () => Math.max(0, deadline - Date.now()),
    }

    try {
      const event = raw.length > 0 ? JSON.parse(raw) : undefined
      const result = await runHandler(handler, event, context)
      await post(
        `/invocation/${requestId}/response`,
        result === undefined ? 'null' : JSON.stringify(result),
      )
    } catch (error) {
      await reportError(`/invocation/${requestId}/error`, error)
    }
    currentRequestId = null
  }
}

main().catch(error => crash(error, 'Runtime.ExitError'))
