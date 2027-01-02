package dev.wendy.kit

import kotlinx.coroutines.*
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import java.util.concurrent.atomic.AtomicLong

/** Serializes host activation, retirement and VPN cleanup for the shared native runtime. */
class MobileRuntime(private val scope: CoroutineScope, private val apply: suspend (Boolean, String, String) -> Unit) {
    private val owner = AtomicLong()
    private val changes = Mutex()
    // A hidden window can still own active previews until its grace period ends.
    // Read and write this token only under changes.
    private var activeOwner: Long? = null

    fun claim(): Long = owner.incrementAndGet()
    suspend fun update(token: Long, active: Boolean, account: String, organization: String): Boolean = changes.withLock {
        if (owner.get() != token) return@withLock false
        if (!active) activeOwner = null
        apply(active, account, organization)
        if (active) activeOwner = token
        owner.get() == token
    }

    /** Release the VPN's native session unless the current host still needs it. */
    suspend fun pauseAfterVpn(isVisible: () -> Boolean) = changes.withLock {
        // Recheck after queued host changes. A later resume must wait for this pause.
        if (activeOwner != owner.get() && !isVisible()) apply(false, "", "")
    }

    fun release(token: Long, account: String, organization: String): Job = scope.launch {
        try { update(token, false, account, organization) }
        catch (e: CancellationException) { throw e }
        catch (e: Exception) { android.util.Log.w("WendyRuntime", "Could not retire Activity runtime", e) }
    }
}
