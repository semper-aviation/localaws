// Every way out to a blocked host fails with an error naming it.
const https = require('node:https')
const http2 = require('node:http2')
const tls = require('node:tls')

const settle = p => p.then(() => ({ ok: true }), err => ({ message: err.message, code: err.code, cause: err.cause && err.cause.message, causeCode: err.cause && err.cause.code }))

const viaGet = url =>
  new Promise((resolve, reject) => {
    const req = https.get(url, res => {
      res.resume()
      resolve()
    })
    req.on('error', reject)
  })

const viaTLS = host =>
  new Promise((resolve, reject) => {
    const socket = tls.connect({ host, port: 443, servername: host }, resolve)
    socket.on('error', reject)
  })

const viaHTTP2 = authority =>
  new Promise((resolve, reject) => {
    const session = http2.connect(authority)
    session.on('error', reject)
    session.on('connect', resolve)
  })

async function main() {
  const out = {}
  out.get = await settle(viaGet('https://unknown.example/secret?token=abc'))
  out.fetch = await settle(fetch('https://unknown.example/fetched', { method: 'POST', body: 'x' }))
  out.rule = await settle(viaGet('https://blocked.example.com/'))
  out.tlsToFake = await settle(viaTLS('api.sendgrid.com'))
  out.http2 = await settle(viaHTTP2('https://grpc.unknown.example'))
  out.aws = await settle(fetch('https://sts.amazonaws.com/'))
  process.stdout.write(JSON.stringify(out))
}

main()
