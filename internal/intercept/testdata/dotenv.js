// The app loads its env file over the environment, as Goodwin's API does.
require('dotenv').config({ override: true })
process.stdout.write(JSON.stringify({ queue: process.env.QUEUE_URL, profile: process.env.AWS_PROFILE ?? null, other: process.env.OTHER }))
