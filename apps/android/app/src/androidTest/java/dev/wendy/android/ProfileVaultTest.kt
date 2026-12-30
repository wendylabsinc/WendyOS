package dev.wendy.android

import android.util.Base64
import androidx.test.core.app.ApplicationProvider
import androidx.test.ext.junit.runners.AndroidJUnit4
import java.security.KeyStore
import java.util.concurrent.Executors
import java.util.concurrent.TimeUnit
import org.json.JSONObject
import org.junit.Assert.*
import org.junit.Test
import org.junit.runner.RunWith

@RunWith(AndroidJUnit4::class)
class ProfileVaultTest {
    private val app = ApplicationProvider.getApplicationContext<WendyApplication>()
    private val services = PlatformServices(app)

    private fun call(method: String, purpose: String, data: ByteArray): JSONObject {
        val args = json(
            "purpose" to Base64.encodeToString(purpose.toByteArray(), Base64.NO_WRAP),
            "data" to Base64.encodeToString(data, Base64.NO_WRAP),
        )
        val request = json("method" to method, "args" to args)
        return JSONObject(services.invoke(request.toString().toByteArray()).decodeToString())
    }

    private fun JSONObject.bytes(): ByteArray {
        assertFalse(has("error"))
        return Base64.decode(getString("value"), Base64.NO_WRAP)
    }

    @Test fun largeProfilesUseFreshIVsAndANonExportableKey() {
        val purpose = "test/config"
        val profile = ByteArray(256 * 1024) { it.toByte() }
        val sealed = call("profile.seal", purpose, profile).bytes()
        val another = call("profile.seal", purpose, profile).bytes()
        assertEquals(profile.size + 12 + 16, sealed.size)
        assertFalse(sealed.copyOf(12).contentEquals(another.copyOf(12)))
        assertTrue(profile.contentEquals(call("profile.open", purpose, sealed).bytes()))
        val store = KeyStore.getInstance("AndroidKeyStore").apply { load(null) }
        val key = checkNotNull(store.getKey("dev.wendy.host.profile.v1", null))
        assertNull(key.encoded)
    }

    @Test fun corruptAndMisroutedRecordsFailWithoutLeakingData() {
        val purpose = "test/config"
        val sealed = call("profile.seal", purpose, "synthetic".toByteArray()).bytes()
        fun rejected(scope: String, record: ByteArray) {
            val result = call("profile.open", scope, record)
            assertEquals("Android Keystore could not access the protected profile", result.getString("error"))
            assertFalse(result.has("value"))
        }
        rejected("test/local-key", sealed)
        rejected(purpose, sealed.copyOf(8))
        rejected(purpose, sealed.copyOf().apply { this[lastIndex] = (last().toInt() xor 1).toByte() })
        assertTrue("synthetic".toByteArray().contentEquals(call("profile.open", purpose, sealed).bytes()))
    }

    @Test fun concurrentFilesUseTheSameKeystoreKey() {
        val workers = Executors.newFixedThreadPool(4)
        try {
            val writes = List(8) { index ->
                workers.submit<ByteArray> { ProfileVault.seal(byteArrayOf(index.toByte()), byteArrayOf(42)) }
            }
            val records = writes.map { it.get(20, TimeUnit.SECONDS) }
            records.forEachIndexed { index, record ->
                assertArrayEquals(byteArrayOf(42), ProfileVault.open(byteArrayOf(index.toByte()), record))
            }
        } finally {
            workers.shutdownNow()
        }
    }
}
