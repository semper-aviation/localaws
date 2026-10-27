// A Nylas webhook function for nylas_test.go: it checks the signature the
// way a real callback does, then reads the message back through the Nylas
// API (folders, message, attachments) like a webhook processor.
const crypto = require('crypto')

exports.handler = async event => {
  const raw = event.isBase64Encoded ? Buffer.from(event.body, 'base64').toString() : event.body
  const expected = crypto.createHmac('sha256', process.env.NYLAS_WEBHOOK_SECRET).update(raw).digest('hex')
  if (event.headers['x-nylas-signature'] !== expected) {
    return { statusCode: 401, body: JSON.stringify({ error: 'bad signature' }) }
  }
  const notification = JSON.parse(raw)
  const { grant_id: grant, id } = notification.data.object
  const api = path => fetch(`${process.env.NYLAS_API_URI}/v3/grants/${encodeURIComponent(grant)}${path}`, {
    headers: { Authorization: `Bearer ${process.env.NYLAS_API_KEY}` },
  })
  const folders = []
  let token = ''
  do {
    const page = await (await api(`/folders?limit=2${token ? `&page_token=${encodeURIComponent(token)}` : ''}`)).json()
    folders.push(...page.data)
    token = page.next_cursor || ''
  } while (token)
  const sent = folders.find(f => (f.attributes || []).includes('\\Sent'))
  const message = (await (await api(`/messages/${encodeURIComponent(id)}`)).json()).data
  const attachments = []
  for (const a of message.attachments) {
    const res = await api(`/attachments/${encodeURIComponent(a.id)}/download?message_id=${encodeURIComponent(id)}`)
    attachments.push({ type: res.headers.get('content-type'), text: await res.text() })
  }
  return {
    statusCode: 200,
    body: JSON.stringify({
      type: notification.type, sentFolder: sent && sent.id, subject: message.subject, unread: message.unread, attachments,
      folders: message.folders, metadata: message.metadata, payloadMetadata: notification.data.object.metadata,
    }),
  }
}
