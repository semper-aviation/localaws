// Fixture handlers for manager_test.go.
let invocations = 0

exports.echo = async (event, context) => {
  invocations += 1
  console.log(`echo ${JSON.stringify(event)}`)
  return {
    event,
    requestId: context.awsRequestId,
    functionName: context.functionName,
    hasTimeLeft: context.getRemainingTimeInMillis() > 0,
    warmInvocations: invocations,
    region: process.env.AWS_REGION,
  }
}

exports.callback = (event, context, callback) => {
  setTimeout(() => callback(null, { style: 'callback' }), 5)
}

exports.throws = async () => {
  throw new TypeError('boom')
}

exports.slow = () => new Promise(resolve => setTimeout(resolve, 5000))

exports.crash = async () => {
  process.exit(3)
}

exports.partial = async event => ({
  batchItemFailures: event.Records.filter(r => r.body === 'fail').map(r => ({ itemIdentifier: r.messageId })),
})

// The first event leaves a write running after the handler returns, as an
// un-awaited promise would; a later one reports whether it has happened.
exports.leaveWorkRunning = async event => {
  const fs = require('node:fs')
  const marker = `${process.env.MARKER_DIR}/${event.key}`
  if (event.schedule) {
    setTimeout(() => fs.writeFileSync(marker, 'done'), 200)
    return false
  }
  // Give a timer that came due while frozen its turn first.
  await new Promise(resolve => setTimeout(resolve, 50))
  return fs.existsSync(marker)
}

exports.failOnce = async event => {
  const fs = require('node:fs')
  const marker = `${process.env.MARKER_DIR}/${event.key}`
  if (!fs.existsSync(marker)) {
    fs.writeFileSync(marker, 'seen')
    throw new Error('first attempt fails')
  }
  return 'second attempt ok'
}

exports.countRecords = async event => event.Records.length

exports.neverSettles = () => new Promise(() => {})

exports.runtimeEnv = async () => ({
  executionEnv: process.env.AWS_EXECUTION_ENV,
  initializationType: process.env.AWS_LAMBDA_INITIALIZATION_TYPE,
  runtimeDir: process.env.LAMBDA_RUNTIME_DIR,
  traceId: process.env._X_AMZN_TRACE_ID,
})
