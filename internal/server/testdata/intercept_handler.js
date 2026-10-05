// A function for egress_test.go that calls real service URLs, as deployed
// code does; the intercept preload sends each to localaws.
const https = require('node:https')

const send = (url, options, body) =>
  new Promise((resolve, reject) => {
    const req = https.request(url, options, res => {
      const chunks = []
      res.on('data', c => chunks.push(c))
      res.on('end', () => resolve({ status: res.statusCode, body: Buffer.concat(chunks).toString() }))
    })
    req.on('error', reject)
    req.end(body)
  })

const awsJSON = (url, target, version, payload) =>
  send(url, { method: 'POST', headers: { 'content-type': `application/x-amz-json-${version}`, 'x-amz-target': target } }, JSON.stringify(payload))

exports.handler = async () => {
  const out = { preload: process.execArgv.some(a => a.endsWith('intercept.cjs')), loaded: Boolean(globalThis[Symbol.for('localaws.intercept.loaded')]) }
  out.mail = (await send('https://api.sendgrid.com/v3/mail/send', { method: 'POST', headers: { authorization: 'Bearer SG.x', 'content-type': 'application/json' } },
    JSON.stringify({ personalizations: [{ to: [{ email: 'a@example.test' }] }], from: { email: 'b@example.test' }, subject: 's', content: [{ type: 'text/plain', value: 'v' }] }))).status
  out.hook = (await fetch('https://hooks.zapier.com/hooks/catch/1/abc/', { method: 'POST', body: '{"x":1}' })).status
  out.sqs = (await awsJSON('https://sqs.us-east-2.amazonaws.com/', 'AmazonSQS.SendMessage', '1.0', { QueueUrl: 'https://sqs.us-east-2.amazonaws.com/123456789012/orders', MessageBody: 'hi' })).status
  out.events = JSON.parse((await awsJSON('https://events.us-east-2.amazonaws.com/', 'AWSEvents.PutEvents', '1.1', { Entries: [{ Source: 'app.test', DetailType: 'Thing', Detail: '{"n":1}' }] })).body)
  out.s3 = (await send('https://bkt.s3.us-east-2.amazonaws.com/k.txt', { method: 'PUT', headers: { 'content-type': 'text/plain' } }, 'stored')).status
  try {
    await fetch('https://api.unknown.example/x')
    out.unknown = 'reached'
  } catch (err) {
    out.unknown = err.cause && err.cause.code
  }
  return out
}
