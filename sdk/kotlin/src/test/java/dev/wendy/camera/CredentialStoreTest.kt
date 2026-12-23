package dev.wendy.camera

import java.io.IOException
import org.junit.Assert.*
import org.junit.Test

class CredentialStoreTest {
    private class Vault : CredentialStore {
        var saved: ByteArray? = null
        var locked = false
        override fun load(): ByteArray? {
            if (locked) throw IOException()
            return saved?.copyOf()
        }
        override fun save(record: ByteArray) {
            if (locked) throw IOException()
            saved = record.copyOf()
        }
        override fun clear() {
            if (locked) throw IOException()
            saved = null
        }
    }

    private val vault = Vault()
    private val callbacks = CredentialStoreCallbacks(vault)

    @Test fun binaryRecordSurvivesOwnerReplacementAndExplicitClear() {
        assertNull(callbacks.load())
        val expected = byteArrayOf(0, -1, 92, 0)
        val borrowed = expected.copyOf()
        callbacks.save(borrowed)
        assertArrayEquals(ByteArray(expected.size), borrowed)
        val next = CredentialStoreCallbacks(vault)
        assertArrayEquals(expected, next.load())
        next.clear()
        next.clear()
        assertNull(callbacks.load())
    }

    @Test fun failedWriteWipesBorrowedBytesAndLeavesCommittedValue() {
        callbacks.save(byteArrayOf(1))
        vault.locked = true
        val borrowed = byteArrayOf(2)
        assertThrows(IOException::class.java) { callbacks.load() }
        assertThrows(IOException::class.java) { callbacks.save(borrowed) }
        assertArrayEquals(byteArrayOf(0), borrowed)
        assertThrows(IOException::class.java) { callbacks.clear() }
        vault.locked = false
        assertArrayEquals(byteArrayOf(1), callbacks.load())
    }

    @Test fun recordsHaveTheSameBoundsInBothDirections() {
        for (size in listOf(1, 1 shl 20)) {
            callbacks.save(ByteArray(size))
            assertEquals(size, callbacks.load()?.size)
        }
        for (size in listOf(0, (1 shl 20) + 1)) {
            vault.saved = ByteArray(size)
            assertThrows(IllegalArgumentException::class.java) { callbacks.load() }
            val borrowed = ByteArray(size) { 1 }
            assertThrows(IllegalArgumentException::class.java) { callbacks.save(borrowed) }
            assertArrayEquals(ByteArray(size), borrowed)
        }
    }
}
