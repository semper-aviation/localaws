// An unknown host is let out (and fails here only for want of DNS), with
// one warning however many requests.
const https = require('node:https')

const attempt = () =>
  new Promise(resolve => {
    const req = https.get('https://unknown.invalid/one', () => resolve('connected'))
    req.on('error', err => resolve(err.code))
  })

async function main() {
  const first = await attempt()
  const second = await attempt()
  process.stdout.write(JSON.stringify({ first, second }))
}

main()
