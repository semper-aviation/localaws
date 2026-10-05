// A function for google_test.go that sends pushes with the real
// firebase-admin as a deployed Lambda does, to Google's own hosts: the
// intercept preload is all that sends them to localaws (FCM over HTTP/2,
// OAuth over HTTPS). Returns what each call returned.
const crypto = require('crypto')
const admin = require('firebase-admin')

const summary = (r) =>
  r.success ? { success: true, messageId: r.messageId } : { success: false, code: r.error.code, message: r.error.message }
const failure = (err) => ({ code: err.code || err.errorInfo?.code, message: err.message })

exports.handler = async () => {
  const out = { preload: Boolean(globalThis[Symbol.for('localaws.intercept.loaded')]) }
  // As Goodwin's setupFirebase does: FIREBASE_* with the key from a
  // one-line env value, so with escaped newlines.
  const app = admin.initializeApp({
    credential: admin.credential.cert({
      projectId: process.env.FIREBASE_PROJECT_ID,
      clientEmail: process.env.FIREBASE_CLIENT_EMAIL,
      privateKey: process.env.FIREBASE_PRIVATE_KEY.replace(/\\n/gm, '\n'),
    }),
  })
  const others = []
  try {
    // The key file marker works as a service account JSON.
    const fromFile = admin.credential.cert(JSON.parse(process.env.GOOGLE_SERVICE_ACCOUNT))
    out.keyFileToken = await fromFile.getAccessToken().then((t) => ({ tokenType: typeof t.access_token, expiresIn: t.expires_in }))
    const messaging = admin.messaging(app)

    const multicast = await messaging.sendEachForMulticast({
      tokens: ['device-1', 'invalid-2', 'invalid-argument-3', 'mismatched-4', 'quota-exceeded-5'],
      notification: { title: 'Empty leg', body: 'KTEB → KPBI' },
      data: { quoteId: 'q-1' },
      android: { priority: 'high' },
      apns: { payload: { aps: { sound: 'default' } } },
    })
    out.multicast = { successCount: multicast.successCount, failureCount: multicast.failureCount, responses: multicast.responses.map(summary) }

    // send() takes HTTP/1.1.
    out.single = await messaging.send({ topic: 'empty-legs', data: { leg: 'KTEB-KPBI' } })
    out.dryRun = await messaging.send({ token: 'device-7', notification: { title: 'Dry' } }, true)
    out.reserved = await messaging.sendEach([{ token: 'device-8', data: { 'google.c.a.e': '1' } }]).then((r) => r.responses.map(summary))
    out.unregistered = await messaging.send({ token: 'invalid-9' }).catch(failure)

    // Another account's assertion is passed on to Google's token endpoint.
    const key = crypto.generateKeyPairSync('rsa', { modulusLength: 2048 }).privateKey.export({ type: 'pkcs8', format: 'pem' })
    const otherApp = admin.initializeApp(
      { credential: admin.credential.cert({ projectId: 'real-project', clientEmail: 'real@real-project.iam.gserviceaccount.com', privateKey: key }) },
      'other',
    )
    others.push(otherApp)
    out.otherAccount = await admin.messaging(otherApp).send({ token: 'device-10' }).catch(failure)

    // Late GOAWAY or session errors would fail the invocation here, as
    // firebase-admin throws them from event handlers.
    await new Promise((resolve) => setTimeout(resolve, 500))
    return out
  } finally {
    await Promise.all([app, ...others].map((a) => a.delete()))
  }
}
