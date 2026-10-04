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

exports.failOnce = async event => {
  const fs = require('node:fs')
  const marker = `${process.env.MARKER_DIR}/${event.key}`
  if (!fs.existsSync(marker)) {
    fs.writeFileSync(marker, 'seen')
    throw new Error('first attempt fails')
  }
  return 'second attempt ok'
}
