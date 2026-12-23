package dev.wendy.camera

import java.io.Closeable
import java.io.File
import java.util.concurrent.FutureTask
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit
import kotlin.concurrent.thread
import org.junit.Assert.*
import org.junit.Test

class UnlockStoreTest {
    private var now = 0L
    private val owner = UnlockStore { now }
    private var writes = 0
    private var wipes = 0
    private val vault = object : CredentialStore {
        override fun load() = byteArrayOf(42)
        override fun save(record: ByteArray) { writes++ }
        override fun clear() { writes++ }
    }

    @Test fun browserCanStartWithoutOpeningStorageAndExpiryDeniesEveryCallback() {
        assertTrue(owner.available(browser = true))
        assertFalse(owner.available())
        assertThrows(UnlockException::class.java) { owner.load() }
        owner.activate(vault, 100) { wipes++ }
        now = 99
        assertArrayEquals(byteArrayOf(42), owner.load())
        owner.save(byteArrayOf(1))
        now = 100
        assertFalse(owner.available(browser = true))
        assertThrows(UnlockException::class.java) { owner.load() }
        assertThrows(UnlockException::class.java) { owner.save(byteArrayOf(2)) }
        assertThrows(UnlockException::class.java) { owner.clear() }
        assertEquals(1, writes)
        owner.close()
        assertEquals(1, wipes)
    }

    @Test fun admittedWriteOrClearMustFinishBeforeANewerRecordCommits() {
        for (remove in listOf(false, true)) {
            val disk = Any()
            val file = File.createTempFile("sdk", ".login")
            val admitted = CountDownLatch(1)
            val resume = CountDownLatch(1)
            val started = CountDownLatch(1)
            val store = object : CredentialStore {
                override fun load() = file.readBytes()
                private fun pause() {
                    admitted.countDown()
                    check(resume.await(5, TimeUnit.SECONDS))
                }
                override fun save(record: ByteArray) {
                    if (record[0].toInt() == 1) pause()
                    file.writeBytes(record)
                }
                override fun clear() { pause(); file.delete() }
            }
            val first = UnlockStore(disk) { now }
            val second = UnlockStore(disk) { now }
            first.activate(store, 100) {}
            try {
                val old = FutureTask { if (remove) first.clear() else first.save(byteArrayOf(1)) }
                thread { old.run() }
                assertTrue(admitted.await(5, TimeUnit.SECONDS))
                first.close()
                second.activate(store, 100) {}
                val next = FutureTask { started.countDown(); second.save(byteArrayOf(2)) }
                thread { next.run() }
                assertTrue(started.await(5, TimeUnit.SECONDS))
                assertThrows(java.util.concurrent.TimeoutException::class.java) { next.get(100, TimeUnit.MILLISECONDS) }
                resume.countDown()
                old.get(5, TimeUnit.SECONDS)
                next.get(5, TimeUnit.SECONDS)
                assertArrayEquals(byteArrayOf(2), second.load())
            } finally {
                resume.countDown()
                second.close()
                file.delete()
            }
        }
    }

    @Test fun queuedSaveAndClearCannotPassRetirementWhileWaitingForDisk() {
        val disk = Any()
        val old = UnlockStore(disk) { now }
        val replacement = UnlockStore(disk) { now }
        old.activate(vault, 100) {}
        val waiting = CountDownLatch(2)
        val workers = synchronized(disk) {
            val queued = listOf({ old.save(byteArrayOf(1)) }, { old.clear() }).map { operation ->
                thread {
                    waiting.countDown()
                    runCatching(operation)
                }
            }
            assertTrue(waiting.await(5, TimeUnit.SECONDS))
            old.close()
            replacement.activate(vault, 100) {}
            replacement.save(byteArrayOf(2))
            queued
        }
        workers.forEach { it.join() }
        assertEquals(1, writes)
    }

    @Test fun retirementClosesLiveAndLateDevicesAndCannotBeReversed() {
        var closed = 0
        owner.activate(vault, 100) { wipes++ }
        owner.track(Closeable { closed++ })
        val removed = Closeable { error("Caller already closed this device") }
        owner.track(removed)
        owner.release(removed)
        owner.close()
        owner.close()
        assertEquals(1, closed)
        val failure = assertThrows(CameraException::class.java) {
            owner.track(Closeable { closed++ })
        }
        assertEquals(Failure.CLOSED, failure.reason)
        assertEquals(2, closed)
        assertThrows(UnlockException::class.java) { owner.activate(vault, 100) { wipes++ } }
        assertEquals(2, wipes)
        assertFalse(owner.available(browser = true))
    }
}
