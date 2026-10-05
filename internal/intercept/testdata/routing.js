// Sends one request per way of making one and prints what the stand-in
// localaws saw for each.
const http = require('node:http')
const https = require('node:https')
const http2 = require('node:http2')

const body = res =>
  new Promise((resolve, reject) => {
    const chunks = []
    res.on('data', c => chunks.push(c))
    res.on('end', () => resolve(JSON.parse(Buffer.concat(chunks).toString())))
    res.on('error', reject)
  })

const viaRequest = (mod, url, options = {}, payload) =>
  new Promise((resolve, reject) => {
    const req = mod.request(url, options, res => body(res).then(resolve, reject))
    req.on('error', reject)
    req.end(payload)
  })

const viaOptions = (mod, options) =>
  new Promise((resolve, reject) => {
    const req = mod.request(options, res => body(res).then(resolve, reject))
    req.on('error', reject)
    req.end()
  })

const viaGet = (mod, url) =>
  new Promise((resolve, reject) => {
    mod.get(url, res => body(res).then(resolve, reject)).on('error', reject)
  })

const viaFetch = async (url, init) => {
  const res = await fetch(url, init)
  const seen = await res.json()
  return { ...seen, responseUrl: res.url }
}

const viaHTTP2 = (authority, headers) =>
  new Promise((resolve, reject) => {
    const session = http2.connect(authority)
    session.on('error', reject)
    const req = session.request(headers)
    const chunks = []
    req.on('data', c => chunks.push(c))
    req.on('end', () => {
      session.close()
      resolve(JSON.parse(Buffer.concat(chunks).toString()))
    })
    req.on('error', reject)
    req.end(JSON.stringify({ message: { token: 't' } }))
  })

async function main() {
  const out = {}
  out.sendgrid = await viaRequest(https, 'https://api.sendgrid.com/v3/mail/send', { method: 'POST', headers: { 'content-type': 'application/json' } }, '{"a":1}')
  out.slackGet = await viaGet(https, 'https://slack.com/api/conversations.list?limit=2')
  out.twilioEdge = await viaOptions(https, { hostname: 'api.dublin.ie1.twilio.com', path: '/2010-04-01/Accounts/AC1/Messages.json', method: 'POST', agent: new https.Agent({ keepAlive: true }) })
  out.twilioLookups = await viaGet(https, new URL('https://lookups.twilio.com/v2/PhoneNumbers/+15005550006'))
  out.zapier = await viaFetch('https://Hooks.Zapier.com./hooks/catch/1/abc/', { method: 'POST', body: '{"x":1}', headers: { 'content-type': 'application/json' } })
  out.s3Virtual = await viaFetch('https://my.bucket.s3.us-east-2.amazonaws.com/a/b.png')
  out.s3Path = await viaRequest(https, 'https://s3.us-east-2.amazonaws.com/bkt/k?x-id=GetObject')
  out.sqs = await viaRequest(https, 'https://sqs.us-east-2.amazonaws.com/', { method: 'POST', headers: { 'x-amz-target': 'AmazonSQS.SendMessage' } }, '{}')
  out.sqsLegacy = await viaRequest(https, 'https://us-east-2.queue.amazonaws.com/123456789012/orders')
  out.bedrock = await viaFetch(new Request('https://bedrock-runtime.us-east-2.amazonaws.com/model/m/converse', { method: 'POST', body: '{"messages":[]}' }))
  out.oauthPath = await viaFetch('https://www.googleapis.com/oauth2/v4/token', { method: 'POST', body: 'grant_type=x' })
  out.plainHTTP = await viaRequest(http, 'http://hooks.zapier.com/hooks/catch/2/')
  out.fcm = await viaHTTP2('https://fcm.googleapis.com', { ':method': 'POST', ':scheme': 'https:', ':path': '/v1/projects/p/messages:send', 'content-type': 'application/json' })
  process.stdout.write(JSON.stringify(out))
}

main().catch(err => {
  process.stderr.write(String(err && err.stack) + '\n')
  process.exit(1)
})
