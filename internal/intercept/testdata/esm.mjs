// ES modules bind node:https's request at import; the preload's patch must
// reach them too.
import { request } from 'node:https'

const seen = await new Promise((resolve, reject) => {
  const req = request('https://api.hubapi.com/crm/v3/objects/deals', res => {
    const chunks = []
    res.on('data', c => chunks.push(c))
    res.on('end', () => resolve(JSON.parse(Buffer.concat(chunks).toString())))
  })
  req.on('error', reject)
  req.end()
})
process.stdout.write(JSON.stringify(seen))
