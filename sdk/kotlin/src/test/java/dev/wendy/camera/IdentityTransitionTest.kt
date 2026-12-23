package dev.wendy.camera

import kotlinx.coroutines.*
import kotlinx.coroutines.flow.MutableStateFlow
import org.json.JSONObject
import org.junit.Assert.*
import org.junit.Test
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit

class IdentityTransitionTest {
    private fun login(tenant: String) = JSONObject().put("profile", JSONObject().put("tenant", tenant))

    @Test fun droppedIdentityCannotExposeAnotherOwnersAssets() = runBlocking {
        val session = MutableStateFlow<AccountState>(AccountState.SignedOut)
        session.changeIdentity { login("a") }
        val release = CompletableDeferred<Unit>()
        val previous = async(start = CoroutineStart.UNDISPATCHED) {
            runCatching { session.authenticated { release.await(); JSONObject().put("assets", "b") } }
        }
        val suspended = CountDownLatch(1)
        val committed = CountDownLatch(1)
        val handoff = launch(start = CoroutineStart.UNDISPATCHED) {
            session.changeIdentity {
                nativeTransition(cancel = {}) {
                    check(suspended.await(5, TimeUnit.SECONDS))
                    login("b").also { committed.countDown() }
                }
            }
        }
        suspended.countDown()
        assertTrue(committed.await(5, TimeUnit.SECONDS))
        suspend fun checkBlocked() {
            val result = runCatching { session.authenticated { error("Unexpected native request") } }
            assertEquals(Failure.SIGN_IN, (result.exceptionOrNull() as CameraException).reason)
        }
        checkBlocked()
        handoff.cancelAndJoin()
        checkBlocked()
        release.complete(Unit)
        assertEquals(Failure.CLOSED, (previous.await().exceptionOrNull() as CameraException).reason)
        session.changeIdentity { login("b") }
        assertEquals("b", (session.value as AccountState.SignedIn).profile.tenant)
    }
}
