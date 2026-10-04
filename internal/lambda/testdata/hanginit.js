// Never finishes loading until MARKER_DIR/ready exists.
const fs = require('node:fs')
if (!fs.existsSync(`${process.env.MARKER_DIR}/ready`)) {
  Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0)
}
exports.handler = async () => 'loaded'
