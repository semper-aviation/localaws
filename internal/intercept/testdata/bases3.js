// Addresses buckets on localaws's own host, as the AWS SDK does given
// AWS_ENDPOINT_URL_S3, and prints what the stand-in localaws saw.
const http = require('node:http')

const base = new URL(JSON.parse(process.env.LOCALAWS_INTERCEPT).base)

const viaRequest = (url, options) =>
  new Promise((resolve, reject) => {
    const req = http.request(url, options, res => {
      const chunks = []
      res.on('data', c => chunks.push(c))
      res.on('end', () => resolve(JSON.parse(Buffer.concat(chunks).toString())))
    })
    req.on('error', reject)
    req.end()
  })

async function main() {
  const seen = {}
  seen.fetch = await (await fetch(`http://my.bucket.${base.host}/a/b.png`)).json()
  seen.request = await viaRequest(`http://bkt.${base.host}/k?x-id=PutObject`, { method: 'PUT' })
  seen.plain = await viaRequest(`${base.origin}/bkt/k`, {})
  // Port 1 serves nothing: the request must fail rather than reach localaws.
  let otherPort = ''
  try {
    await fetch(`http://bkt.${base.hostname}:1/k`)
  } catch (err) {
    otherPort = String((err.cause && err.cause.code) || err.code || err.message)
  }
  process.stdout.write(JSON.stringify({ seen, otherPort }))
}

main().catch(err => {
  process.stderr.write(String(err && err.stack) + '\n')
  process.exit(1)
})
