import assert from 'node:assert/strict'
import { readFile } from 'node:fs/promises'
import { test } from 'node:test'
import { setImmediate } from 'node:timers/promises'
import { runInNewContext } from 'node:vm'

const worker = await readFile(new URL('../public/wendy-worker.js', import.meta.url), 'utf8')

test('a mesh batch shares one credential lock and returns independent replies', async () => {
  const calls = []
  const replies = []
  let locked = false
  let acquisitions = 0
  const self = {
    wendyBridgeAccount: "test",
    location: new URL('http://localhost/wendy-worker.js?account=test'),
    postMessage: reply => replies.push(reply),
    wendyRequest: json => {
      assert.ok(locked)
      const call = JSON.parse(json)
      calls.push(call)
      if (call.method === 'auth-restore') self.postMessage({ id: call.id, result: { tenant: 'fleet' } })
    },
    navigator: { locks: { async request(name, run) {
      assert.equal(name, 'wendy-bi-credentials:test')
      acquisitions++
      locked = true
      try { await run() } finally { locked = false }
    } } },
  }
  // Stand in for Go's message boundary so the test controls when each device answers.
  runInNewContext(worker, { self, URL, importScripts() {}, fetch: () => new Promise(() => {}) })
  const batch = [1, 2, 3].map(id => ({ id, method: 'mesh-topology', params: { id: String(id), tenant: 'fleet' } }))
  self.onmessage({ data: batch })
  await setImmediate()
  assert.deepEqual(calls.map(call => call.method), ['auth-restore', ...batch.map(call => call.method)])
  assert.equal(acquisitions, 1)
  self.postMessage({ id: 2, error: 'Tunnel closed' })
  await setImmediate()
  assert.deepEqual(replies, [{ id: 2, error: 'Tunnel closed' }])
  assert.ok(locked)
  self.postMessage({ id: 3, result: 'ok' })
  self.postMessage({ id: 1, result: 'ok' })
  await setImmediate()
  assert.deepEqual(replies.map(reply => reply.id), [2, 3, 1])
  assert.equal(locked, false)
})
