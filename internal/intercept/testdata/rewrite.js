// A server whose responses carry image URLs; the preload rewrites them.
const http = require('node:http')
const zlib = require('node:zlib')

const real = 'https://img-bucket.s3.us-east-2.amazonaws.com/'
const server = http.createServer((req, res) => {
  switch (req.url) {
    case '/json': {
      // As Express's res.json does: headers, then end(body).
      const payload = JSON.stringify({ logo: real + 'logos/a.png', other: 'https://example.com/x' })
      res.setHeader('Content-Type', 'application/json; charset=utf-8')
      res.setHeader('Content-Length', Buffer.byteLength(payload))
      return res.end(payload)
    }
    case '/streamed': {
      const page = `<img src="${real}p.png">`
      res.writeHead(200, { 'Content-Type': 'text/html', 'Content-Length': Buffer.byteLength(page) })
      // The URL is split across two writes.
      res.write(page.slice(0, 20))
      return res.end(page.slice(20))
    }
    case '/gzip':
      res.writeHead(200, { 'Content-Type': 'application/json', 'Content-Encoding': 'gzip' })
      return res.end(zlib.gzipSync(JSON.stringify({ logo: real + 'z.png' })))
    case '/png':
      res.setHeader('Content-Type', 'image/png')
      return res.end(Buffer.from(real))
    case '/unset':
      res.setHeader('Content-Type', 'text/plain')
      return res.end('https://.s3.us-east-2.amazonaws.com/x')
  }
  res.statusCode = 404
  res.end()
})

server.listen(0, '127.0.0.1', async () => {
  const base = `http://127.0.0.1:${server.address().port}`
  const out = {}
  for (const path of ['/json', '/streamed', '/gzip', '/png', '/unset']) {
    const res = await fetch(base + path)
    const raw = Buffer.from(await res.arrayBuffer())
    out[path] = {
      // fetch has already decoded the gzip body.
      body: raw.toString(),
      length: res.headers.get('content-length'),
      bytes: raw.length,
    }
  }
  const head = await fetch(base + '/json', { method: 'HEAD' })
  out.head = { length: head.headers.get('content-length') }
  server.close()
  process.stdout.write(JSON.stringify(out))
})
