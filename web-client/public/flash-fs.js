// Go's js/wasm os package expects Node-style fs callbacks. Only the directory
// tree and open descriptors live in memory. File contents live in this job's
// origin-private directory so multi-GiB images can be sought and streamed.
// qcomflash stores full partition images in tar, including many GiB of zeros.
// Pack nonzero writes together during sequential extraction. Firehose sees the
// original byte offsets and lengths, including zeros between extents.
class PackedImage {
  size = 0
  extents = []

  append(io, bytes, at) {
    if (at !== this.size) throw new Error('Expected sequential flash image extraction.')
    // Typed-array slices from Go are usually word-aligned. Check whole words
    // on that path since most of a rootfs consists of zero-filled blocks.
    let i = 0
    if (bytes.byteOffset % 4 === 0) {
      const words = new Uint32Array(bytes.buffer, bytes.byteOffset, Math.floor(bytes.length / 4))
      while (i < words.length && words[i] === 0) i++
      i *= 4
    }
    while (i < bytes.length && bytes[i] === 0) i++
    if (i < bytes.length) {
      const last = this.extents.at(-1)
      const offset = last ? last.offset + last.end - last.start : 0
      if (io.write(bytes, { at: offset }) !== bytes.length) throw new Error('Browser storage is full.')
      if (last && last.end === at) last.end += bytes.length
      else this.extents.push({ start: at, end: at + bytes.length, offset })
    }
    this.size += bytes.length
    return bytes.length
  }

  read(io, bytes, at) {
    const n = Math.max(0, Math.min(bytes.length, this.size - at))
    bytes.fill(0, 0, n)
    // Find the first extent ending after the requested offset.
    let low = 0, high = this.extents.length
    while (low < high) {
      const mid = Math.floor((low + high) / 2)
      if (this.extents[mid].end <= at) low = mid + 1
      else high = mid
    }
    for (let i = low; i < this.extents.length; i++) {
      const extent = this.extents[i]
      if (extent.start >= at + n) break
      const start = Math.max(extent.start, at)
      const dest = bytes.subarray(start - at, Math.min(extent.end - at, n))
      if (io.read(dest, { at: extent.offset + start - extent.start }) !== dest.length) throw new Error('Incomplete flash image in browser storage.')
    }
    return n
  }
}

self.mountFlashFiles = function (directory, packImages = false) {
  const files = new Map([['/', {}], ['/tmp', {}]])
  const descriptors = new Map()
  let next = 10
  const fs = self.fs
  const flags = fs.constants = { O_WRONLY: 1, O_RDWR: 2, O_CREAT: 64, O_EXCL: 128, O_TRUNC: 512, O_APPEND: 1024, O_DIRECTORY: 65536 }
  const path = name => '/' + name.split('/').filter(s => s && s !== '.').join('/')
  const parent = name => name.slice(0, name.lastIndexOf('/')) || '/'
  function fail(code) { throw Object.assign(new Error(code), { code }) }
  function lookup(name) { return files.get(path(name)) ?? fail('ENOENT') }
  function stat(entry) {
    const size = entry.image?.size ?? entry.io?.getSize() ?? entry.size ?? 0
    return { size, mode: entry.handle ? 0o100644 : 0o40755, isDirectory: () => !entry.handle,
      dev: 1, ino: entry.id ?? 1, nlink: 1, uid: 0, gid: 0, rdev: 0, blksize: 4096,
      blocks: Math.ceil(size / 512), atimeMs: 0, mtimeMs: 0, ctimeMs: 0 }
  }
  const children = name => Array.from(files.keys()).filter(key => key !== '/' && parent(key) === path(name))
  function mkdir(name) {
    if (files.has(path(name))) fail('EEXIST')
    if (lookup(parent(path(name))).handle) fail('ENOTDIR')
    files.set(path(name), {})
  }
  async function create(name) {
    if (lookup(parent(path(name))).handle) fail('ENOTDIR')
    const id = next++
    const handle = await directory.getFileHandle(String(id), { create: true })
    const entry = { id, handle, refs: 0, size: 0 }
    // Only the archive extractor writes these files. The generated enrollment
    // filesystem uses ordinary random-access writes outside this directory.
    if (packImages && path(name).startsWith('/extracted.tmp/')) entry.image = new PackedImage()
    files.set(path(name), entry)
    return entry
  }
  async function open(name, mode) {
    let entry = files.get(path(name))
    if (!entry) {
      if (!(mode & flags.O_CREAT)) fail('ENOENT')
      entry = await create(name)
    } else if ((mode & flags.O_CREAT) && (mode & flags.O_EXCL)) fail('EEXIST')
    if (entry.handle) {
      entry.io ??= await entry.handle.createSyncAccessHandle()
      if (mode & flags.O_TRUNC) {
        entry.io.truncate(0)
        if (entry.image) entry.image = new PackedImage()
      }
      entry.refs++
    }
    const fd = next++
    descriptors.set(fd, { entry, position: 0 })
    return fd
  }
  function close(fd) {
    const { entry } = descriptors.get(fd) ?? fail('EBADF')
    descriptors.delete(fd)
    if (entry.handle && --entry.refs === 0) {
      entry.size = entry.io.getSize()
      entry.io.close()
      entry.io = null
    }
  }
  function transfer(write, fd, buf, start, length, position) {
    const file = descriptors.get(fd) ?? fail('EBADF')
    const slice = buf.subarray(start, start + length)
    const options = { at: position ?? file.position }
    const { image, io } = file.entry
    let n
    if (image) n = write ? image.append(io, slice, options.at) : image.read(io, slice, options.at)
    else n = write ? io.write(slice, options) : io.read(slice, options)
    if (!write && n && file.entry.onRead) file.entry.onRead(options.at + n, file.entry.size)
    if (position == null) file.position += n
    return n
  }
  const methods = {
    mkdir, open, close,
    stat: name => stat(lookup(name)), lstat: name => stat(lookup(name)),
    fstat: fd => stat((descriptors.get(fd) ?? fail('EBADF')).entry),
    ftruncate: (fd, size) => descriptors.get(fd).entry.io.truncate(size),
    fsync: fd => descriptors.get(fd).entry.io.flush(),
    readdir: name => children(name).map(key => key.slice(key.lastIndexOf('/') + 1)),
    read: (...args) => transfer(false, ...args),
    write: (fd, buf, ...args) => fd <= 2 ? fs.writeSync(fd, buf) : transfer(true, fd, buf, ...args),
    async unlink(name) {
      const entry = lookup(name)
      if (!entry.handle) fail('EISDIR')
      await directory.removeEntry(String(entry.id))
      files.delete(path(name))
    },
    rmdir(name) {
      if (lookup(name).handle) fail('ENOTDIR')
      if (children(name).length) fail('ENOTEMPTY')
      files.delete(path(name))
    },
    rename(oldName, newName) {
      const from = path(oldName), to = path(newName)
      lookup(from)
      if (files.has(to)) fail('EEXIST')
      for (const [name, entry] of Array.from(files)) {
        if (name === from || name.startsWith(from + '/')) {
          files.set(to + name.slice(from.length), entry)
          files.delete(name)
        }
      }
    },
  }
  for (const [key, method] of Object.entries(methods)) {
    fs[key] = (...args) => {
      const callback = args.pop()
      Promise.resolve().then(() => method(...args)).then(
        value => callback(null, value),
        error => callback(Object.assign(new Error(error.message), { code: error.name === 'QuotaExceededError' ? 'ENOSPC' : typeof error.code === 'string' ? error.code : 'EIO' })),
      )
    }
  }
  return {
    async download(name, response, expected, progress, onRead) {
      const reader = response.body.getReader()
      const fd = await open(name, flags.O_CREAT | flags.O_EXCL)
      let size = 0
      try {
        for (;;) {
          const { done, value } = await reader.read()
          if (done) break
          size += value.length
          if (size > expected) throw new Error('Flashpack exceeds its published size.')
          if (transfer(true, fd, value, 0, value.length, null) !== value.length) throw new Error('Browser storage is full.')
          progress(size, expected)
        }
        if (size !== expected) throw new Error('Flashpack download was incomplete.')
        lookup(name).onRead = onRead
      } finally { close(fd); await reader.cancel().catch(() => {}) }
    },
  }
}
