package dev.wendy.camera

import android.content.Context
import android.util.AtomicFile
import androidx.test.core.app.ApplicationProvider
import java.io.File
import java.security.SecureRandom
import javax.crypto.AEADBadTagException
import org.junit.Assert.*
import org.junit.Test

class ProtectedRecordTest {
    @Test fun renewalSurvivesReopenButRetiredOwnersCannotReadOrChangeTheSlot() {
        val app = ApplicationProvider.getApplicationContext<Context>()
        val file = AtomicFile(File.createTempFile("sdk", ".login", app.noBackupFilesDir))
        val key = ByteArray(32).also { SecureRandom().nextBytes(it) }
        val id = byteArrayOf(1)
        val first = UnlockedRecord(file, id, key.copyOf())
        val second = UnlockedRecord(file, id, key)
        try {
            first.save("initial".toByteArray())
            first.save("renewed".toByteArray())
            assertFalse(file.readFully().decodeToString().contains("renewed"))
            first.wipe()
            assertThrows(IllegalStateException::class.java) { first.load() }
            assertThrows(IllegalStateException::class.java) { first.clear() }
            assertThrows(IllegalStateException::class.java) { first.save(byteArrayOf(2)) }
            assertThrows(AEADBadTagException::class.java) {
                UnlockedRecord(file, byteArrayOf(2), key).load()
            }
            assertArrayEquals("renewed".toByteArray(), second.load())
            second.clear()
            assertNull(second.load())
        } finally {
            second.wipe()
            file.delete()
        }
        assertArrayEquals(ByteArray(32), key)
    }
}
