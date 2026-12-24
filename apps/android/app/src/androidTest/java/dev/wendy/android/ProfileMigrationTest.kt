package dev.wendy.android

import dev.wendy.kit.*
import dev.wendy.ui.*
import dev.wendy.sites.*
import dev.wendy.vpn.*

import androidx.test.core.app.ApplicationProvider
import androidx.test.ext.junit.runners.AndroidJUnit4
import androidx.test.platform.app.InstrumentationRegistry
import java.io.File
import java.util.UUID
import kotlinx.coroutines.runBlocking
import org.json.JSONArray
import org.junit.Assert.*
import org.junit.Assume.assumeTrue
import org.junit.Test
import org.junit.runner.RunWith

/** scripts/test-profile-migration.sh owns the fresh process required by each phase. */
@RunWith(AndroidJUnit4::class)
class ProfileMigrationTest {
    private val marker = "fake-profile-sentinel"
    private val header = "WENDY-VAULT:1\n".toByteArray()

    @Test fun checkNativeProfile(): Unit = runBlocking {
        val arguments = InstrumentationRegistry.getArguments()
        val run = arguments.getString("wendyProfileRun")
        assumeTrue("Use the isolated migration test runner", run != null)
        val phase = arguments.getString("wendyProfilePhase")
        val app = ApplicationProvider.getApplicationContext<WendyApplication>()
        val dir = app.noBackupFilesDir.resolve("vault-test-${UUID.fromString(run)}")
        val file = dir.resolve("config.json")
        val backend = app.backend
        suspend fun initialize() {
            backend.call("Initialize", dir.absolutePath, app.cacheDir.absolutePath)
        }
        when (phase) {
            "legacy" -> writeLegacyProfile(dir)
            "restart" -> assertProtected(file)
            "corrupt" -> {
                val original = file.readBytes()
                val damaged = original.copyOf().apply { this[lastIndex] = (last().toInt() xor 1).toByte() }
                file.writeBytes(damaged)
                try {
                    initialize()
                    fail("Unexpected success while opening corrupted profile")
                } catch (error: BackendFailure) {
                    assertFalse(error.message.orEmpty().contains(marker))
                    assertTrue(file.readBytes().contentEquals(damaged))
                } finally {
                    file.writeBytes(original)
                }
            }
            else -> error("Unknown migration phase")
        }
        // In the last phase this also checks same-process retry after a failed open.
        initialize()
        val accounts = backend.call("Accounts") as JSONArray
        assertEquals(1, accounts.length())
        val observed = accounts.getJSONObject(0)
        assertEquals("fixture", observed.getString("Context"))
        assertTrue(observed.getBoolean("Active"))
        assertEquals(1, observed.getInt("State"))
        assertFalse(accounts.toString().contains(marker))
        for (name in listOf(
            "config.json", "local-operator-key.pem", ".pem-tmp-partial",
            "tls-sessions/fixture.tlssession", ".wendy-profile-v1",
        )) assertProtected(dir.resolve(name))
        if (phase == "corrupt") assertTrue(dir.deleteRecursively())
    }

    private fun assertProtected(file: File) {
        val stored = file.readBytes()
        assertTrue(stored.take(header.size) == header.toList())
        assertFalse(stored.decodeToString().contains(marker))
    }

    private fun writeLegacyProfile(dir: File) {
        check(dir.mkdir())
        dir.resolve("local-operator-key.pem").writeText(
            "-----BEGIN PRIVATE KEY-----\nU3ludGhldGlj\n-----END PRIVATE KEY-----\n",
        )
        dir.resolve(".pem-tmp-partial").writeText(marker)
        check(dir.resolve("tls-sessions").mkdir())
        dir.resolve("tls-sessions/fixture.tlssession").writeText(marker)
        dir.resolve("config.json").writeText(
            """
            {
                "auth":[{"name":"fixture","cloudGRPC":"fixture.invalid:443","apiKey":"$marker",
                    "refreshToken":"$marker", "dpopPrivateKey":"$marker", "litePrivateKey":"$marker",
                    "registryPrivateKey":"$marker","certificates":[{"pemPrivateKey":"$marker"}]}],
                "currentContext":"fixture"
            }
            """.trimIndent(),
        )
    }
}
