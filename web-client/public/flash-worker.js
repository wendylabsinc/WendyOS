// Dedicated installer worker. No cloud session or credentials are needed.
importScripts('wasm_exec.js', 'flash-fs.js')
let resolveUSB, rejectUSB, finishStage, storage, ready = false, running = false
let lastProgress = 0
self.flashStatus = message => postMessage({ status: message })
self.flashProgress = (done, total) => {
  if (Date.now() - lastProgress < 200 && done < total) return
  lastProgress = Date.now()
  postMessage({ percent: Math.min(100, Math.round(done * 100 / total)) })
}
self.flashStageFinished = error => finishStage(error)
self.flashUSB = (method, ...args) => new Promise((resolve, reject) => {
  resolveUSB = resolve
  rejectUSB = reject
  postMessage({ usb: method, args }, method === 'write' ? [args[0].buffer] : [])
})
async function init(folder, hash, edl) {
  const directory = await (await navigator.storage.getDirectory()).getDirectoryHandle(folder, { create: true })
  storage = self.mountFlashFiles(directory, edl)
  const response = await fetch(new URL('wendy-flash.wasm.gz', self.location))
  if (!response.ok) throw new Error('Could not download the WendyOS WASM installer.')
  let bytes = await response.arrayBuffer()
  if (new Uint8Array(bytes)[0] === 0x1f) {
    bytes = await new Response(new Blob([bytes]).stream().pipeThrough(new DecompressionStream('gzip'))).arrayBuffer()
  }
  const digest = new Uint8Array(await crypto.subtle.digest('SHA-256', bytes))
  if (Array.from(digest, n => n.toString(16).padStart(2, '0')).join('') !== hash) throw new Error('WASM installer checksum mismatch.')
  const go = new Go()
  const { instance } = await WebAssembly.instantiate(bytes, go.importObject)
  go.run(instance).catch(error => postMessage({ fatal: error.message }))
  ready = true
}
function stage(...args) {
  return new Promise((resolve, reject) => {
    finishStage = error => error ? reject(new Error(error)) : resolve()
    self.wendyFlash(...args)
  })
}
self.onmessage = async ({ data }) => {
  if ('usbResult' in data) {
    if (data.error) rejectUSB(data.error)
    else resolveUSB(data.usbResult)
    return
  }
  if (running) return
  running = true
  try {
    if (data.cmd === 'prepare') {
      const r = data.release
      const edl = r.board !== 'jetson-agx-thor'
      await init(data.folder, data.hash, edl)
      const url = 'https://storage.googleapis.com/storage/v1/b/wendyos-images-public/o/' + encodeURIComponent(r.path) + '?alt=media'
      self.flashStatus('Downloading the WendyOS flashpack…')
      const response = await fetch(url, { credentials: 'omit' })
      if (!response.ok || !response.body) throw new Error('Could not download the flashpack (HTTP ' + response.status + ').')
      // Go reads the archive twice, first for SHA-256 and then for extraction.
      let archivePasses = 0
      const archive = edl ? '/bundle.tar.gz' : '/jetson-agx-thor-' + r.version + '.flashpack.tar.zst'
      await storage.download(archive, response, r.size, self.flashProgress, (read, total) => {
        self.flashProgress(read, total)
        if (read === total && ++archivePasses === 2) self.flashStatus('Checking extracted images…')
      })
      self.flashStatus('Verifying the flashpack SHA-256…')
      await stage(edl ? 'prepare-edl' : 'prepare', edl ? r.board : r.version, r.checksum, r.size)
    } else if (ready && data.cmd === 'boot') await stage('boot', data.chip)
    else if (ready && data.cmd === 'identify-edl') await stage(data.cmd)
    else if (ready && (data.cmd === 'write' || data.cmd === 'write-edl')) await stage(data.cmd, data.enrollment ? JSON.stringify(data.enrollment) : '')
    else throw new Error('Unknown or unprepared flash stage.')
    postMessage({ finished: true })
  } catch (error) {
    const message = error.message ?? String(error)
    const full = error.name === 'QuotaExceededError' || /no space left on device/i.test(message)
    postMessage({ error: full ? 'Browser storage is full. Use a regular browser window or free up disk space, then retry.' : message })
  }
  finally { running = false }
}
