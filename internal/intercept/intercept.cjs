'use strict'
// localaws outbound interception, preloaded (node --require) into every
// Lambda process and into commands started with `localaws run`. It routes the
// process's outbound HTTP by host name, so the code needs no base-URL
// overrides: a host localaws.json maps to a fake goes to that fake over plain
// HTTP on localaws; an AWS service host goes to localaws's own emulator; any
// other host follows intercept.unknown (allow, warn or block).
//
// It patches http/https request and get, globalThis.fetch, http2.connect and,
// as a safety net for clients that open TLS themselves, tls.connect. Its
// settings arrive as JSON in LOCALAWS_INTERCEPT; without them it does nothing.
// It also keeps localaws's variables authoritative over dotenv, and rewrites
// configured URL prefixes in the bodies of the HTTP responses the process
// serves (rewriteResponses).

const http = require('node:http')
const https = require('node:https')
const http2 = require('node:http2')
const net = require('node:net')
const tls = require('node:tls')
const path = require('node:path')
const Module = require('node:module')
const { urlToHttpOptions } = require('node:url')

const LOADED = Symbol.for('localaws.intercept.loaded')

function readConfig() {
  const raw = process.env.LOCALAWS_INTERCEPT
  if (!raw) return null
  try {
    const cfg = JSON.parse(raw)
    return cfg && typeof cfg.base === 'string' ? cfg : null
  } catch (err) {
    process.stderr.write(`localaws: LOCALAWS_INTERCEPT is not valid JSON (${err.message}); outbound requests are not intercepted\n`)
    return null
  }
}

const cfg = globalThis[LOADED] ? null : readConfig()
if (cfg) {
  globalThis[LOADED] = true
  install(cfg)
}

function install(cfg) {
  const base = new URL(cfg.base)
  const baseHost = base.hostname.replace(/^\[|\]$/g, '')
  const basePort = Number(base.port || 80)
  const baseHostPort = base.host
  const unknown = cfg.unknown === 'block' || cfg.unknown === 'allow' ? cfg.unknown : 'warn'
  const rules = (cfg.rules || []).slice().sort(bySpecificity)
  const label = process.env.AWS_LAMBDA_FUNCTION_NAME || cfg.process || path.basename(process.argv[1] || process.argv0 || 'node')

  const orig = {
    httpRequest: http.request,
    httpsRequest: https.request,
    fetch: globalThis.fetch,
    http2Connect: http2.connect,
    tlsConnect: tls.connect,
  }
  // Requests to localaws reuse connections; idle ones don't keep the process up.
  const localAgent = new http.Agent({ keepAlive: true })

  // --- routing

  function normHost(host) {
    return String(host || '')
      .toLowerCase()
      .replace(/^\[|\]$/g, '')
      .replace(/\.$/, '')
  }

  function isLocal(host) {
    return (
      host === '' ||
      host === 'localhost' ||
      host.endsWith('.localhost') ||
      host === baseHost ||
      host === '::1' ||
      host === '0:0:0:0:0:0:0:1' ||
      /^127\.\d+\.\d+\.\d+$/.test(host) ||
      host.startsWith('::ffff:127.')
    )
  }

  function literalLabels(pattern) {
    return pattern.split('.').filter(l => l !== '*').length
  }

  // An exact host beats a pattern; then the pattern with more literal labels.
  function bySpecificity(a, b) {
    const wa = a.host.includes('*') ? 1 : 0
    const wb = b.host.includes('*') ? 1 : 0
    if (wa !== wb) return wa - wb
    return (
      literalLabels(b.host) - literalLabels(a.host) ||
      (b.path || '').length - (a.path || '').length ||
      a.host.localeCompare(b.host)
    )
  }

  // A leading "*" label stands for one or more labels; a "*" elsewhere for
  // exactly one.
  function matches(pattern, host) {
    const p = pattern.split('.')
    const h = host.split('.')
    const at = (pi, hi) => {
      if (pi === p.length) return hi === h.length
      if (hi >= h.length) return false
      if (p[pi] === '*' && pi === 0) {
        for (let k = hi + 1; k <= h.length - (p.length - 1); k++) if (at(1, k)) return true
        return false
      }
      if (p[pi] !== '*' && p[pi] !== h[hi]) return false
      return h[hi] !== '' && at(pi + 1, hi + 1)
    }
    return at(0, 0)
  }

  // Bucket hosts: <bucket>.s3[.-]<region>.amazonaws.com, the legacy global
  // and website endpoints; path-style hosts have no bucket part. Mirrors
  // intercept.S3Bucket in Go.
  const S3_HOST = /^(?:(.+)\.)?s3(?:[.-][a-z0-9-]+)*\.amazonaws\.com(?:\.cn)?$/
  // Services localaws emulates, answered at its root by X-Amz-Target or path.
  const AWS_API_HOST = /^(sqs|kms|secretsmanager|lambda|events)(?:-fips)?\.[a-z0-9-]+\.(?:amazonaws\.com(?:\.cn)?|api\.aws)$/
  const SQS_LEGACY_HOST = /^(?:[a-z0-9-]+\.)?queue\.amazonaws\.com(?:\.cn)?$/
  const AWS_HOST = /\.(?:amazonaws\.com(?:\.cn)?|api\.aws)$/

  function s3Path(host, p) {
    const m = S3_HOST.exec(host)
    if (!m) return null
    return m[1] ? '/' + m[1] + (p.startsWith('/') ? p : '/' + p) : p
  }

  // localaws's own endpoint addressed virtual-hosted style: an AWS SDK given
  // AWS_ENDPOINT_URL_S3=http://localaws:4566 asks for <bucket>.localaws:4566,
  // a name nothing resolves. Only the base's port counts, so another app on a
  // .localhost name is left alone. Mirrors intercept.BaseS3Bucket in Go.
  const BUCKET = /^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$/
  const baseSuffix = '.' + baseHost.toLowerCase()

  function baseS3(host, port, p) {
    if (net.isIP(baseHost) || Number(port) !== basePort || !host.endsWith(baseSuffix)) return null
    const bucket = host.slice(0, -baseSuffix.length)
    if (!BUCKET.test(bucket)) return null
    return '/' + bucket + (p.startsWith('/') ? p : '/' + p)
  }

  function local(host, target, p) {
    return { action: 'local', host, target, path: p.startsWith('/') ? p : '/' + p }
  }

  // decide says what happens to a request for host+path on port: null
  // leaves it alone (a local address), otherwise {action:
  // local|allow|warn|block}. Without a path (a connection, not a request)
  // rules scoped to a path prefix don't apply. A bucket on localaws's own
  // host goes to its S3 even without an intercept section: localaws gave the
  // process that endpoint.
  function decide(rawHost, rawPath, port) {
    const host = normHost(rawHost)
    if (rawPath != null) {
      const s3 = baseS3(host, port, rawPath)
      if (s3) return local(host, 's3', s3)
    }
    if (!cfg.route) return null
    if (isLocal(host)) return null
    const p = rawPath || '/'
    for (const rule of rules) {
      if (rule.path && (rawPath == null || !p.startsWith(rule.path))) continue
      if (!matches(rule.host, host)) continue
      switch (rule.kind) {
        case 'allow':
          return { action: 'allow', host, target: 'allow' }
        case 'block':
          return { action: 'block', host, target: 'block', reason: `localaws.json intercept.hosts maps ${rule.host} to "block"` }
        case 'twilio':
          // Twilio's SDK picks a product host (api, lookups, verify…), with an
          // optional edge and region: <product>[.<edge>][.<region>].twilio.com.
          return local(host, rule.target, rule.prefix + '/' + host.split('.')[0] + p)
        case 's3': {
          const s3 = s3Path(host, p)
          if (s3) return local(host, rule.target, s3)
          return local(host, rule.target, p)
        }
        default:
          return local(host, rule.target, (rule.prefix || '') + p)
      }
    }
    if (cfg.aws) {
      const s3 = s3Path(host, p)
      if (s3) return local(host, 's3', s3)
      const api = AWS_API_HOST.exec(host)
      if (api) return local(host, api[1], p)
      if (SQS_LEGACY_HOST.test(host)) return local(host, 'sqs', p)
    }
    const what = AWS_HOST.test(host) ? 'an AWS service localaws does not emulate' : 'not in localaws.json intercept.hosts'
    if (unknown === 'block') {
      return { action: 'block', host, target: 'unknown', reason: `${host} is ${what}, and intercept.unknown is "block" (map it in intercept.hosts to a fake, or to "allow")` }
    }
    return { action: unknown, host, target: 'unknown', what }
  }

  // --- reporting: allow, warn and block decisions go to localaws in batches
  // (requests routed to localaws are recorded there).

  const pending = new Map()
  const warned = new Set()
  let timer = null

  function note(d, method, rawPath) {
    const pathname = String(rawPath || '/').split('?')[0].slice(0, 200)
    if (d.action === 'warn' && !warned.has(d.host)) {
      warned.add(d.host)
      process.stderr.write(`localaws: ${method} https://${d.host}${pathname} went to the real network: ${d.host} is ${d.what} (intercept.unknown is "warn")\n`)
    }
    const key = [d.action, d.host, method, d.target].join(' ')
    const entry = pending.get(key)
    if (entry) {
      entry.count++
      entry.path = pathname
    } else {
      pending.set(key, { decision: d.action, host: d.host, method, path: pathname, target: d.target, count: 1 })
    }
    if (!timer) {
      timer = setTimeout(flush, 300)
      timer.unref()
    }
  }

  // flush sends what is pending; it settles when localaws has it (or after
  // a second), and never fails.
  function flush() {
    clearTimeout(timer)
    timer = null
    if (pending.size === 0) return Promise.resolve()
    const body = JSON.stringify({ process: label, records: [...pending.values()] })
    pending.clear()
    return new Promise(resolve => {
      try {
        const req = orig.httpRequest(
          {
            hostname: baseHost,
            port: basePort,
            method: 'POST',
            path: '/_localaws/api/egress',
            agent: false,
            timeout: 1000,
            headers: { 'content-type': 'application/json', 'content-length': Buffer.byteLength(body) },
          },
          res => {
            res.resume()
            res.on('end', resolve)
            res.on('error', resolve)
          },
        )
        req.on('timeout', () => req.destroy())
        req.on('error', resolve)
        req.end(body)
      } catch {
        // Reporting never breaks the request it reports on.
        resolve()
      }
    })
  }
  process.on('beforeExit', flush)
  // The Lambda bootstrap calls it before answering: a frozen environment
  // runs no timers.
  globalThis[Symbol.for('localaws.intercept.flush')] = flush

  function blockError(d, method, url) {
    const err = new Error(`localaws blocked ${method} ${url}: ${d.reason}`)
    err.code = 'ECONNREFUSED'
    err.errno = -61
    err.syscall = 'connect'
    err.hostname = d.host
    return err
  }

  function routedHeaders(d) {
    return { 'x-localaws-original-host': d.host, 'x-localaws-target': d.target, 'x-localaws-process': label }
  }

  // --- http and https

  function plainHeaders(headers) {
    const out = {}
    if (Array.isArray(headers)) {
      for (let i = 0; i + 1 < headers.length; i += 2) {
        const k = String(headers[i])
        out[k] = k in out ? [].concat(out[k], headers[i + 1]) : headers[i + 1]
      }
      return out
    }
    return Object.assign(out, headers)
  }

  function withoutHost(headers) {
    for (const k of Object.keys(headers)) if (k.toLowerCase() === 'host') delete headers[k]
    return headers
  }

  // Options that only mean something for TLS or for the original connection.
  const CONNECTION_OPTIONS = [
    'agent', 'createConnection', 'socketPath', 'servername', 'ca', 'cert', 'key', 'pfx', 'passphrase',
    'rejectUnauthorized', 'checkServerIdentity', 'secureContext', 'secureOptions', 'secureProtocol', 'ciphers',
    'ecdhCurve', 'minVersion', 'maxVersion', 'session', 'ALPNProtocols', 'localAddress', 'lookup', 'family',
    'hints', 'defaultPort', '_defaultAgent', 'href', 'origin', 'search', 'searchParams', 'hash', 'pathname',
  ]

  function parseRequestArgs(args) {
    let i = 0
    let url = null
    if (typeof args[0] === 'string') {
      url = new URL(args[0])
      i = 1
    } else if (args[0] instanceof URL) {
      url = args[0]
      i = 1
    }
    let options = {}
    if (args[i] && typeof args[i] === 'object') options = args[i++]
    const cb = typeof args[i] === 'function' ? args[i] : undefined
    return { options: url ? Object.assign(urlToHttpOptions(url), options) : Object.assign({}, options), cb }
  }

  function wrapRequest(defaultProtocol, original) {
    return function request(...args) {
      let parsed
      try {
        parsed = parseRequestArgs(args)
      } catch {
        return original.apply(this, args)
      }
      const { options, cb } = parsed
      if (options.socketPath) return original.apply(this, args)
      const method = String(options.method || 'GET').toUpperCase()
      const reqPath = options.path || '/'
      const protocol = options.protocol || (options.agent && options.agent.protocol) || defaultProtocol
      const port = options.port || options.defaultPort || (protocol === 'https:' ? 443 : 80)
      const d = decide(options.hostname || options.host || 'localhost', reqPath, port)
      if (!d) return original.apply(this, args)
      if (d.action === 'allow' || d.action === 'warn') {
        note(d, method, reqPath)
        return original.apply(this, args)
      }
      if (d.action === 'block') {
        note(d, method, reqPath)
        const err = blockError(d, method, `${protocol}//${d.host}${reqPath.split('?')[0]}`)
        const req = orig.httpRequest(
          { hostname: baseHost, port: basePort, method, path: '/', agent: false, createConnection: () => new net.Socket() },
          cb,
        )
        req.destroy(err)
        return req
      }
      const routed = Object.assign({}, options)
      for (const k of CONNECTION_OPTIONS) delete routed[k]
      routed.protocol = 'http:'
      routed.hostname = baseHost
      routed.host = baseHost
      routed.port = basePort
      routed.path = d.path
      routed.agent = localAgent
      routed.headers = Object.assign(withoutHost(plainHeaders(options.headers)), { host: baseHostPort }, routedHeaders(d))
      return orig.httpRequest(routed, cb)
    }
  }

  http.request = wrapRequest('http:', orig.httpRequest)
  https.request = wrapRequest('https:', orig.httpsRequest)
  // get calls the module's own request, not the export, so both are patched.
  http.get = function get(...args) {
    const req = http.request(...args)
    req.end()
    return req
  }
  https.get = function get(...args) {
    const req = https.request(...args)
    req.end()
    return req
  }

  // --- fetch

  if (typeof orig.fetch === 'function') {
    globalThis.fetch = function fetch(input, init) {
      let url
      try {
        url = new URL(input instanceof Request ? input.url : input instanceof URL ? input.href : String(input))
      } catch {
        return orig.fetch(input, init)
      }
      if (url.protocol !== 'http:' && url.protocol !== 'https:') return orig.fetch(input, init)
      const d = decide(url.hostname, url.pathname + url.search, url.port || (url.protocol === 'https:' ? 443 : 80))
      if (!d) return orig.fetch(input, init)
      const method = String((init && init.method) || (input instanceof Request ? input.method : 'GET')).toUpperCase()
      if (d.action === 'allow' || d.action === 'warn') {
        note(d, method, url.pathname)
        return orig.fetch(input, init)
      }
      if (d.action === 'block') {
        note(d, method, url.pathname)
        return Promise.reject(new TypeError('fetch failed', { cause: blockError(d, method, url.origin + url.pathname) }))
      }
      const target = cfg.base.replace(/\/$/, '') + d.path
      let routedInit
      if (input instanceof Request) {
        const req = new Request(input, init)
        routedInit = { method: req.method, headers: req.headers, signal: req.signal, redirect: req.redirect }
        if (req.body) Object.assign(routedInit, { body: req.body, duplex: 'half' })
      } else {
        routedInit = Object.assign({}, init)
        // A dispatcher carries the real host's TLS or proxy settings.
        delete routedInit.dispatcher
      }
      const headers = new Headers(routedInit.headers)
      for (const [k, v] of Object.entries(routedHeaders(d))) headers.set(k, v)
      routedInit.headers = headers
      return orig.fetch(target, routedInit).then(res => {
        try {
          Object.defineProperty(res, 'url', { value: url.href })
        } catch {
          // Keep the local URL.
        }
        return res
      })
    }
  }

  // --- http2 (FCM, gRPC): localaws answers HTTP/2 without TLS (h2c).

  function stripTLS(options) {
    const out = Object.assign({}, options)
    for (const k of CONNECTION_OPTIONS) delete out[k]
    return out
  }

  http2.connect = function connect(authority, options, listener) {
    if (typeof options === 'function') {
      listener = options
      options = undefined
    }
    let url
    try {
      url = typeof authority === 'string' ? new URL(authority) : new URL(authority.href || `${authority.protocol || 'https:'}//${authority.host || authority.hostname}`)
    } catch {
      return orig.http2Connect.call(this, authority, options, listener)
    }
    const d = decide(url.hostname, null)
    if (!d) return orig.http2Connect.call(this, authority, options, listener)
    if (d.action === 'allow' || d.action === 'warn') {
      note(d, 'CONNECT', '/')
      return orig.http2Connect.call(this, authority, options, listener)
    }
    if (d.action === 'block') {
      note(d, 'CONNECT', '/')
      // A session that fails as a refused connection does: a connection to
      // port 1, which nothing serves, with the error renamed.
      const err = blockError(d, 'CONNECT', url.origin)
      const refused = () => {
        const socket = net.connect({ port: 1, host: '127.0.0.1' })
        socket.once('error', e => Object.assign(e, { message: err.message, hostname: err.hostname }))
        return socket
      }
      return orig.http2Connect.call(this, 'http://127.0.0.1:1', { createConnection: refused }, listener)
    }
    const session = orig.http2Connect.call(this, cfg.base, stripTLS(options), listener)
    const request = session.request
    session.request = function (headers, reqOptions) {
      const h = Object.assign({}, headers)
      let routed = decide(url.hostname, h[':path'] || '/')
      if (!routed || routed.action !== 'local') routed = decide(url.hostname, null)
      h[':path'] = routed.path
      h[':authority'] = baseHostPort
      // localaws is plain HTTP; firebase-admin sends 'https:' (with the
      // colon), which Go's HTTP/2 server refuses outright.
      h[':scheme'] = 'http'
      Object.assign(h, routedHeaders(routed))
      return request.call(this, h, reqOptions)
    }
    return session
  }

  // --- tls.connect: a client with its own HTTP stack (an npm undici, say)
  // gets here without passing the patches above. A host that must not reach
  // the network fails here instead.

  tls.connect = function connect(...args) {
    let host
    const first = args[0]
    if (first && typeof first === 'object') host = first.servername || first.host
    else if (typeof args[1] === 'string') host = args[1]
    else if (args[1] && typeof args[1] === 'object') host = args[1].servername || args[1].host
    if (host && !(first && typeof first === 'object' && first.socket && !first.servername)) {
      const d = decide(host, null)
      if (d && (d.action === 'local' || d.action === 'block')) {
        const blocked = {
          action: 'block',
          host: d.host,
          target: d.target,
          reason:
            d.action === 'local'
              ? `${d.host} goes to localaws's ${d.target}, but this client opened TLS itself, past the http, https, fetch and http2 patches`
              : d.reason,
        }
        note(blocked, 'CONNECT', '/')
        const socket = new tls.TLSSocket(new net.Socket())
        const err = blockError(blocked, 'CONNECT', `tls://${d.host}`)
        process.nextTick(() => socket.destroy(err))
        return socket
      }
    }
    return orig.tlsConnect.apply(this, args)
  }

  try {
    Module.syncBuiltinESMExports()
  } catch {
    // Older Node: CommonJS callers are patched regardless.
  }

  protectEnv(cfg.env || {})
  rewriteResponses(cfg.rewrite || [], cfg.base)

  // --- dotenv: the app may load its env file with override: true, which
  // would put the real queue URLs and keys back over localaws's. Whatever
  // dotenv sets, localaws's variables are set again after it.

  function protectEnv(env) {
    const keys = Object.keys(env)
    if (keys.length === 0) return
    const apply = () => {
      for (const k of keys) {
        if (env[k] === null) delete process.env[k]
        else process.env[k] = env[k]
      }
    }
    // dotenv may already have run (an earlier --require dotenv/config).
    apply()
    const WRAPPED = Symbol.for('localaws.intercept.dotenv')
    const wrap = exports => {
      if (!exports || typeof exports !== 'object' && typeof exports !== 'function') return
      if (exports[WRAPPED] || typeof exports.config !== 'function' || typeof exports.parse !== 'function') return
      for (const name of ['config', 'configDotenv', 'populate']) {
        const fn = exports[name]
        if (typeof fn !== 'function') continue
        exports[name] = function (...args) {
          try {
            return fn.apply(this, args)
          } finally {
            apply()
          }
        }
      }
      exports[WRAPPED] = true
    }
    const load = Module._load
    Module._load = function (request, parent, isMain) {
      const exports = load.apply(this, arguments)
      // dotenv itself, and the dotenv/config preload's require('./lib/main').
      if (typeof request === 'string' && (request === 'dotenv' || /(^|\/)lib\/main(\.js)?$/.test(request))) wrap(exports)
      return exports
    }
  }

  // --- response rewriting: URLs the process serves (image URLs in its JSON,
  // say) are rewritten to localaws, so a browser loads them from local S3.

  function rewriteResponses(rewrites, localBase) {
    if (rewrites.length === 0) return
    const expand = s => {
      let missing = false
      const out = s.replace(/\$\{([A-Za-z_][A-Za-z0-9_]*)\}/g, (_, name) => {
        const v = process.env[name]
        if (!v) missing = true
        return v || ''
      })
      return missing ? null : out
    }
    const localFor = from => {
      let u
      try {
        u = new URL(from)
      } catch {
        return null
      }
      const s3 = s3Path(u.hostname.toLowerCase(), u.pathname)
      return s3 === null ? null : localBase.replace(/\/$/, '') + s3
    }
    // Rules whose variables are unset stay off rather than rewrite "https://.s3…".
    const active = () => {
      const out = []
      for (const r of rewrites) {
        const from = expand(r.from)
        if (!from) continue
        const to = r.to ? expand(r.to) : localFor(from)
        if (to && to !== from) out.push([from, to])
      }
      return out
    }
    const TEXT = /^(text\/(?!event-stream)|application\/(json|javascript|xml|xhtml\+xml|x-www-form-urlencoded|[a-z0-9.+-]*\+(json|xml)))/i
    const STATE = Symbol('localaws.rewrite')
    const CHUNKS = Symbol('localaws.rewrite.chunks')
    const SR = http.ServerResponse.prototype
    const { write, end, writeHead } = SR

    const headerIn = (headers, name) => {
      if (!headers || typeof headers !== 'object' || Array.isArray(headers)) return undefined
      for (const k of Object.keys(headers)) if (k.toLowerCase() === name) return headers[k]
      return undefined
    }
    const decideFor = (res, status, headers) => {
      if (res[STATE] !== undefined) return res[STATE]
      let rules = []
      const type = String(headerIn(headers, 'content-type') ?? res.getHeader('content-type') ?? '')
      const encoding = headerIn(headers, 'content-encoding') ?? res.getHeader('content-encoding')
      const method = res.req && res.req.method
      if (TEXT.test(type) && !encoding && method !== 'HEAD' && status !== 204 && status !== 304 && status >= 200 && !Array.isArray(headers)) {
        rules = active()
      }
      res[STATE] = rules.length > 0 ? rules : null
      if (res[STATE]) res[CHUNKS] = []
      return res[STATE]
    }
    const chunkOf = (chunk, encoding) =>
      Buffer.isBuffer(chunk) ? chunk : typeof chunk === 'string' ? Buffer.from(chunk, typeof encoding === 'string' ? encoding : 'utf8') : Buffer.from(chunk)

    SR.writeHead = function (status, ...rest) {
      if (this[STATE] === undefined) {
        const last = rest.length > 0 && typeof rest[rest.length - 1] === 'object' ? rest[rest.length - 1] : null
        if (decideFor(this, status, last) && last) {
          // The body's length changes; it goes out chunked.
          const copy = Object.assign({}, last)
          for (const k of Object.keys(copy)) if (k.toLowerCase() === 'content-length') delete copy[k]
          rest[rest.length - 1] = copy
        }
        if (this[STATE]) this.removeHeader('content-length')
      }
      return writeHead.call(this, status, ...rest)
    }
    SR.write = function (chunk, encoding, cb) {
      if (this[STATE] === undefined && !this.headersSent) decideFor(this, this.statusCode, null)
      if (!this[STATE] || chunk === undefined || chunk === null) return write.apply(this, arguments)
      this[CHUNKS].push(chunkOf(chunk, encoding))
      const done = typeof encoding === 'function' ? encoding : cb
      if (typeof done === 'function') process.nextTick(done)
      return true
    }
    SR.end = function (chunk, encoding, cb) {
      if (typeof chunk === 'function') {
        cb = chunk
        chunk = undefined
      } else if (typeof encoding === 'function') {
        cb = encoding
        encoding = undefined
      }
      if (this[STATE] === undefined && !this.headersSent) decideFor(this, this.statusCode, null)
      const rules = this[STATE]
      if (!rules) return end.apply(this, arguments)
      if (chunk !== undefined && chunk !== null) this[CHUNKS].push(chunkOf(chunk, encoding))
      let body = Buffer.concat(this[CHUNKS])
      this[CHUNKS] = []
      this[STATE] = null
      let text = body.toString('utf8')
      let changed = false
      for (const [from, to] of rules) {
        if (text.includes(from)) {
          text = text.split(from).join(to)
          changed = true
        }
      }
      if (changed) body = Buffer.from(text, 'utf8')
      if (!this.headersSent) this.setHeader('content-length', body.length)
      return end.call(this, body, cb)
    }
  }
}
