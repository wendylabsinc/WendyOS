package dev.wendy.camera

import android.content.Context
import android.content.ContextWrapper
import java.io.File
import java.util.UUID
import androidx.test.core.app.ApplicationProvider
import org.junit.Assert.assertArrayEquals
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

class AndroidCredentialStoreTest {
    private val deployment = AccountSettings(
        authBase = "https://auth.example.invalid",
        clientId = "contract",
        identityResource = "https://pki.example.invalid/identity",
        identityEndpoint = "https://identity.example.invalid/v1/identity/certificate",
        cloudResource = "https://cloud.example.invalid/api",
        cloudGrpc = "api.example.invalid:443",
        relayIssuer = "https://api.example.invalid",
    )

    @Test fun restoresBackupWhenInterruptedWriteLeftNoBaseFile() {
        val app = ApplicationProvider.getApplicationContext<Context>()
        val directory = File(app.noBackupFilesDir, UUID.randomUUID().toString())
        assertTrue(directory.mkdir())
        val isolated = object : ContextWrapper(app) {
            override fun getNoBackupFilesDir(): File = directory
        }
        val slot = UUID.randomUUID().toString()
        fun store() = AndroidCredentialStore(isolated, deployment, slot)
        try {
            assertNull(store().load())
            store().save("previous".toByteArray())
            // Simulate an interrupted legacy AtomicFile update before reboot or OS upgrade.
            val base = checkNotNull(directory.listFiles()).single()
            assertTrue(base.renameTo(File(directory, base.name + ".bak")))
            assertArrayEquals("previous".toByteArray(), store().load())
            assertTrue(base.exists())
        } finally {
            store().clear()
            directory.delete()
        }
    }

    @Test fun savesAcrossOwnersAndClearsOnlyOneSlot() {
        val context = ApplicationProvider.getApplicationContext<Context>()
        fun store(slot: String) = AndroidCredentialStore(context, deployment, slot)
        try {
            val sample = "fixture".toByteArray()
            store("A").save(sample)
            assertArrayEquals(ByteArray(sample.size), sample)
            store("B").save("second".toByteArray())
            assertArrayEquals("fixture".toByteArray(), store("A").load())
            store("A").save("updated".toByteArray())
            assertArrayEquals("updated".toByteArray(), store("A").load())
            store("A").clear()
            assertNull(store("A").load())
            assertArrayEquals("second".toByteArray(), store("B").load())
        } finally {
            store("A").clear()
            store("B").clear()
        }
    }
}
