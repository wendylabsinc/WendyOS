package dev.wendy.android

import dev.wendy.kit.*
import dev.wendy.ui.*
import dev.wendy.sites.*
import dev.wendy.vpn.*

import kotlinx.coroutines.*
import org.junit.Assert.*
import org.junit.Test

class MobileRuntimeTest {
    @Test fun destroyedOwnerCannotDeactivateItsReplacement() = runBlocking {
        val changes = mutableListOf<Boolean>()
        val runtime = MobileRuntime(this) { active, _, _ -> changes.add(active) }
        val old = runtime.claim()
        assertTrue(runtime.update(old, true, "account", "org"))
        val replacement = runtime.claim()
        val retirement = runtime.release(old, "account", "org")
        assertTrue(runtime.update(replacement, true, "account", "org"))
        retirement.join()
        assertEquals(listOf(true, true), changes)
        runtime.release(replacement, "account", "org").join()
        assertEquals(listOf(true, true, false), changes)
    }
    @Test fun newActivationWaitsForAlreadyStartedCleanup(): Unit = runBlocking {
        val started = CompletableDeferred<Unit>()
        val finish = CompletableDeferred<Unit>()
        val changes = mutableListOf<Boolean>()
        val runtime = MobileRuntime(this) { active, _, _ ->
            if (!active) { started.complete(Unit); finish.await() }
            changes.add(active)
        }
        val old = runtime.claim()
        val retirement = runtime.release(old, "a", "o")
        started.await()
        val replacement = runtime.claim()
        val activation = async { runtime.update(replacement, true, "a", "o") }
        yield()
        assertTrue(changes.isEmpty())
        finish.complete(Unit)
        retirement.join()
        assertTrue(activation.await())
        assertEquals(listOf(false, true), changes)
    }

    @Test fun resumeWaitsForVpnPauseAlreadyInProgress(): Unit = runBlocking {
        val pausing = CompletableDeferred<Unit>()
        val finish = CompletableDeferred<Unit>()
        val changes = mutableListOf<Boolean>()
        val runtime = MobileRuntime(this) { active, _, _ ->
            if (!active) { pausing.complete(Unit); finish.await() }
            changes.add(active)
        }
        val owner = runtime.claim()
        val cleanup = launch { runtime.pauseAfterVpn { false } }
        try {
            withTimeout(5_000) { pausing.await() }
            val resume = async(start = CoroutineStart.UNDISPATCHED) { runtime.update(owner, true, "a", "o") }
            assertFalse(resume.isCompleted)
            finish.complete(Unit)
            assertTrue(resume.await())
        } finally {
            finish.complete(Unit)
            cleanup.join()
        }
        assertEquals(listOf(false, true), changes)
    }

    @Test fun queuedVpnCleanupRechecksVisibilityUnderTheRuntimeLock(): Unit = runBlocking {
        val finish = CompletableDeferred<Unit>()
        val changes = mutableListOf<Boolean>()
        val runtime = MobileRuntime(this) { active, _, _ -> finish.await(); changes.add(active) }
        val owner = runtime.claim()
        val retirement = launch(start = CoroutineStart.UNDISPATCHED) { runtime.update(owner, false, "a", "o") }
        var visible = false
        val cleanup = launch(start = CoroutineStart.UNDISPATCHED) { runtime.pauseAfterVpn { visible } }
        visible = true
        finish.complete(Unit)
        joinAll(retirement, cleanup)
        assertEquals(listOf(false), changes)
    }

    @Test fun vpnStopRespectsGraceButCleansUpAfterRetirement() = runBlocking {
        val changes = mutableListOf<Boolean>()
        val runtime = MobileRuntime(this) { active, _, _ -> changes.add(active) }
        val owner = runtime.claim()
        assertTrue(runtime.update(owner, true, "a", "o"))
        // The window hides before the host's delayed suspension.
        runtime.pauseAfterVpn { false }
        assertEquals(listOf(true), changes)
        assertTrue(runtime.update(owner, false, "a", "o"))
        // A running VPN can keep the native broker alive after the host retires.
        runtime.pauseAfterVpn { false }
        assertEquals(listOf(true, false, false), changes)
    }

    @Test fun replacedOwnerCannotKeepAnIdleVpnRuntimeAlive() = runBlocking {
        val changes = mutableListOf<Boolean>()
        val runtime = MobileRuntime(this) { active, _, _ -> changes.add(active) }
        val old = runtime.claim()
        assertTrue(runtime.update(old, true, "a", "o"))
        val next = runtime.claim()
        runtime.pauseAfterVpn { false }
        assertTrue(runtime.update(next, true, "a", "o"))
        runtime.release(old, "a", "o").join()
        runtime.pauseAfterVpn { false }
        assertEquals(listOf(true, false, true), changes)
    }
}
