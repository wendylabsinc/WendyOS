package dev.wendy.camera

import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit
import kotlinx.coroutines.CoroutineStart
import kotlinx.coroutines.cancelAndJoin
import kotlinx.coroutines.launch
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.yield
import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Test

class NativeCallTest {
    @Test fun cancellationInterruptsReadAndDiscardsLateHandle() = runBlocking {
        val started = CountDownLatch(1)
        val cancelled = CountDownLatch(1)
        val discarded = CountDownLatch(1)
        val job = launch(start = CoroutineStart.UNDISPATCHED) {
            nativeCall(cancel = cancelled::countDown, discard = { if (it == 42) discarded.countDown() }) {
                started.countDown()
                check(cancelled.await(5, TimeUnit.SECONDS))
                42
            }
            error("Late handle delivered to cancelled caller")
        }
        assertTrue(started.await(5, TimeUnit.SECONDS))
        job.cancelAndJoin()
        assertTrue(discarded.await(5, TimeUnit.SECONDS))
    }

    @Test fun cancellationBeforeBrowserDeliveryReleasesPendingAttempt() = runBlocking {
        val suspended = CountDownLatch(1)
        val created = CountDownLatch(1)
        var cleanups = 0
        val job = launch(start = CoroutineStart.UNDISPATCHED) {
            nativeTransition(cancel = {}, abandon = { yield(); assertEquals("opaque-id", it); cleanups++ }) {
                check(suspended.await(5, TimeUnit.SECONDS))
                created.countDown()
                "opaque-id"
            }
            error("Cancelled login reached browser")
        }
        // Keep the caller dispatcher occupied until the worker has created the login.
        suspended.countDown()
        assertTrue(created.await(5, TimeUnit.SECONDS))
        job.cancelAndJoin()
        assertEquals(1, cleanups)
    }

    @Test fun cancelledDuplicateCannotDismissAnExistingLogin() = runBlocking {
        val started = CountDownLatch(1)
        val cancelled = CountDownLatch(1)
        var cleanups = 0
        val job = launch(start = CoroutineStart.UNDISPATCHED) {
            nativeTransition<String>(cancel = cancelled::countDown, abandon = { cleanups++ }) {
                started.countDown()
                check(cancelled.await(5, TimeUnit.SECONDS))
                throw CameraException(Failure.INVALID)
            }
        }
        assertTrue(started.await(5, TimeUnit.SECONDS))
        job.cancelAndJoin()
        assertEquals(0, cleanups)
    }

    @Test fun deliveredLoginStaysPendingForTheBrowser() = runBlocking {
        assertEquals("url", nativeTransition(cancel = { error("cancelled") }, abandon = { error("abandoned") }) { "url" })
    }

    @Test fun callerOwnsSuccessfulReply() = runBlocking {
        var cleanups = 0
        val handle = nativeCall(cancel = { cleanups++ }, discard = { cleanups++ }) { 42 }
        assertEquals(42, handle)
        assertEquals(0, cleanups)
    }
}
