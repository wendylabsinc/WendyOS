import assert from 'node:assert/strict'
import { readFile } from 'node:fs/promises'
import test from 'node:test'
import { promisify } from 'node:util'
import { runInNewContext } from 'node:vm'

test('packed EDL payloads retain exact bytes and logical size across extraction, rename and seek', async () => {
  const self = { fs: {} }
  runInNewContext(await readFile(new URL('../public/flash-fs.js', import.meta.url), 'utf8'), { self })
  const physical = new Uint8Array(128)
  let length = 0
  const io = {
    truncate(n) { length = n },
    getSize: () => length,
    write(bytes, { at }) {
      physical.set(bytes, at)
      length = Math.max(length, at + bytes.length)
      return bytes.length
    },
    read(bytes, { at }) {
      bytes.set(physical.subarray(at, at + bytes.length))
      return bytes.length
    },
    close() {},
  }
  self.mountFlashFiles({ getFileHandle: () => ({ createSyncAccessHandle: () => io }) }, true)
  const { constants, ...fs } = self.fs
  const call = (op, ...args) => promisify(fs[op])(...args)
  await call('mkdir', '/extracted.tmp')
  const fd = await call('open', '/extracted.tmp/rootfs.img', constants.O_CREAT | constants.O_TRUNC)
  const blocks = [new Uint8Array(17), Uint8Array.of(0, 0, 128, 0), Uint8Array.of(4, 8),
    new Uint8Array(32768), Uint8Array.of(0, 0, 0, 0, 0, 7).subarray(1), new Uint8Array(32)]
  const original = Buffer.concat(blocks)
  for (const block of blocks) {
    assert.equal(await call('write', fd, block, 0, block.length, null), block.length)
  }
  await call('close', fd)
  assert.equal(length, 11)
  await call('rename', '/extracted.tmp', '/extracted')
  const name = '/extracted/rootfs.img'
  assert.equal((await call('stat', name)).size, original.length)
  const reader = await call('open', name, 0)
  assert.equal((await call('fstat', reader)).size, original.length)
  for (const [at, size] of [[0, original.length], [original.length - 40, 100], [18, 8], [31, 4], [original.length + 2, 8]]) {
    const expected = original.subarray(at, at + size)
    const result = Buffer.alloc(size, 255)
    assert.equal(await call('read', reader, result, 0, result.length, at), expected.length)
    assert.deepEqual(result.subarray(0, expected.length), expected)
    assert.ok(result.subarray(expected.length).every(n => n === 255))
  }
  await call('close', reader)
})
