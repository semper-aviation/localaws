// Fixture handlers for bridge_test.go.
exports.size = async event => JSON.stringify(event).length

exports.fails = async () => {
  throw new Error('boom')
}

// Pending on a timer, so the runtime does not see an empty event loop.
exports.hangs = () => new Promise(resolve => setTimeout(resolve, 120000))
