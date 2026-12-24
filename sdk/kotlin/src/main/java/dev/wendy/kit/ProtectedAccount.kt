package dev.wendy.kit

import android.app.Activity
import android.os.Build
import android.os.Looper
import android.os.SystemClock
import androidx.annotation.MainThread
import androidx.lifecycle.Lifecycle
import androidx.lifecycle.LifecycleEventObserver
import androidx.lifecycle.LifecycleOwner
import kotlinx.coroutines.*
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import java.io.Closeable
import java.io.IOException
import kotlin.time.Duration
import kotlin.time.Duration.Companion.minutes

/** The Android system authenticators permitted to unlock a protected login. */
enum class UnlockPolicy {
    /** Strong biometrics or the device PIN, pattern or password. */
    USER_PRESENCE,
    /** Strong biometrics only. Android invalidates the key when biometric enrollment changes. */
    CURRENT_BIOMETRICS,
}

/** Local credential access is independent of whether Wendy accepts the saved login. */
enum class UnlockState {
    /** No active account. Request unlock from a foreground action. */
    LOCKED,
    /** An explicit request is in progress. Do not start another. */
    UNLOCKING,
    /** The returned account is usable until stopped, closed or timed out. */
    UNLOCKED,
    /** The maximum lifetime elapsed. Unlock again to obtain a fresh account. */
    EXPIRED,
    /** Android permanently invalidated the key. Enroll a fresh login in a new slot. */
    INVALIDATED,
}

/** Reason for an unsuccessful [ProtectedAccount.unlock] attempt. */
enum class UnlockFailure {
    /** The activity is not resumed or Android temporarily locked authentication. */
    LOCKED,
    /** The user dismissed the prompt or the system interrupted authentication. */
    CANCELLED,
    /** The key is permanently unusable. Existing data has not been replaced. */
    INVALIDATED,
    /** The OS, hardware or enrollment cannot satisfy the requested policy. */
    UNAVAILABLE,
    /** Another attempt or unlocked account already owns this slot. */
    BUSY,
    /** Android could not open or commit the protected key. Retry without clearing it. */
    STORAGE,
}

/** A local authentication error. [reason] describes recovery without disclosing credentials. */
class UnlockException internal constructor(val reason: UnlockFailure) : IOException(reason.name)

/**
 * A foreground-only Wendy login protected by an Android Keystore authentication key.
 * Android 11 or later is required to unlock. No automatic fallback to unprotected storage occurs.
 *
 * Keep one owner per deployment, policy and [slot], for example in a ViewModel.
 * Protected slots are separate from [WendyClient.persistent] and from the other policy.
 * Changing policy or slot starts a distinct login. Call [lock] when leaving the screen.
 *
 * On a button press, call [unlock] and then [WendyClient.restore]. For a new login, call
 * [begin] while locked, open the URL and collect the verified callback. Back in the
 * foreground, [unlock] and pass that callback to [WendyClient.complete]. Never persist
 * the callback. Unlocking alone does not validate credentials or contact Wendy.
 *
 * Stopping the host activity (including rotation), calling [lock], closing the
 * unlocked account or reaching [validFor] closes that account and its devices.
 * In-flight storage operations may finish. Renewal cannot prompt for authentication.
 * Android checks enrollment changes at the next unlock. Use [WendyClient.signOut]
 * while unlocked to revoke and clear the saved login.
 *
 * @param settings Trusted deployment settings.
 * @param slot Nonblank, stable name for this user.
 * @param policy System authentication required at every unlock.
 * @param validFor Maximum foreground lifetime, from one millisecond to 60 minutes.
 */
class ProtectedAccount(
    private val settings: AccountSettings,
    private val slot: String,
    private val policy: UnlockPolicy,
    validFor: Duration = 5.minutes,
) {
    init {
        require(slot.isNotBlank())
        require(validFor.inWholeMilliseconds > 0 && validFor <= 60.minutes)
    }

    // Keep disk access ordered across successive unlocks. Retiring a session
    // only takes its short state lock, never this worker-thread monitor.
    private val disk = slotLocks[slot.hashCode() and (slotLocks.size - 1)]
    private val lifetime = validFor.inWholeMilliseconds
    private val status = MutableStateFlow(UnlockState.LOCKED)
    private var current: Entry? = null
    private var prompt: Job? = null
    private var starting = false

    /** Observe this on the UI thread to hide content as soon as the account locks. */
    val state: StateFlow<UnlockState> = status.asStateFlow()

    private inner class Entry {
        val store = UnlockStore(disk, SystemClock::elapsedRealtime)
        val account = WendyClient(settings, store)
        var timer: Job? = null
        var detach: () -> Unit = {}
    }

    /**
     * Creates a signed-out browser attempt without opening the vault. Call this from
     * the main thread while locked. Call [lock] if the user abandons the browser.
     * @return A private URL for the system browser. See [WendyClient.begin].
     */
    @MainThread
    suspend fun begin(email: String, redirect: String): String {
        requireMain()
        if (starting || current != null || prompt != null) throw UnlockException(UnlockFailure.BUSY)
        val entry = Entry()
        current = entry
        starting = true
        try {
            return entry.account.begin(email, redirect)
        } catch (failure: Exception) {
            if (entry === current) lock()
            throw failure
        } finally {
            starting = false
        }
    }

    /**
     * Prompts only on an explicit foreground action in a resumed activity.
     * Call on the main thread. A successful call returns a fresh signed-out
     * account or the pending [begin] owner. Do not reuse it after locking.
     * If a prompt is dismissed, restart the browser attempt before retrying.
     *
     * @param activity A resumed lifecycle owner such as ComponentActivity.
     * @param title Localized reason for Android's authentication prompt.
     * @throws UnlockException for local failure, including user dismissal.
     * @throws CancellationException if the caller cancels or [lock] interrupts the prompt.
     * @throws WendyException for invalid deployment settings.
     */
    @MainThread
    suspend fun <A> unlock(activity: A, title: CharSequence): WendyClient where A : Activity, A : LifecycleOwner {
        requireMain()
        require(title.isNotBlank())
        if (Build.VERSION.SDK_INT < 30) throw UnlockException(UnlockFailure.UNAVAILABLE)
        if (starting || prompt != null || status.value == UnlockState.UNLOCKED) {
            throw UnlockException(UnlockFailure.BUSY)
        }
        val lifecycle = activity.lifecycle
        fun requireForeground() {
            if (!lifecycle.currentState.isAtLeast(Lifecycle.State.RESUMED)) throw UnlockException(UnlockFailure.LOCKED)
        }
        requireForeground()
        val entry = current ?: Entry().also { current = it }
        val owner = this
        return coroutineScope {
            val operation = currentCoroutineContext().job
            prompt = operation
            status.value = UnlockState.UNLOCKING
            val observer = LifecycleEventObserver { _, event ->
                if (entry === current && event == Lifecycle.Event.ON_STOP) owner.lock()
            }
            lifecycle.addObserver(observer)
            entry.detach = { lifecycle.removeObserver(observer) }
            try {
                val vault = AndroidVault(activity.applicationContext, settings, slot, policy)
                val prepared = withContext(Dispatchers.IO) { synchronized(disk) { vault.prepare() } }
                requireForeground()
                if (!activity.hasWindowFocus()) throw UnlockException(UnlockFailure.LOCKED)
                vault.authenticate(activity, title, prepared)
                withContext(Dispatchers.IO) { synchronized(disk) { vault.open(prepared, entry.store, lifetime) } }
                requireForeground()
                ensureActive()
                if (!entry.store.available()) throw UnlockException(UnlockFailure.LOCKED)
                entry.timer = CoroutineScope(Dispatchers.Main.immediate).launch {
                    delay(lifetime)
                    if (current === entry) retire(UnlockState.EXPIRED)
                }
                val main = activity.mainExecutor
                entry.store.onClose = {
                    main.execute { if (current === entry) owner.lock() }
                }
                status.value = UnlockState.UNLOCKED
                entry.account
            } catch (failure: Exception) {
                if (current === entry) {
                    val invalid = (failure as? UnlockException)?.reason == UnlockFailure.INVALIDATED
                    retire(if (invalid) UnlockState.INVALIDATED else UnlockState.LOCKED)
                }
                throw failure
            } finally {
                if (prompt === operation) prompt = null
            }
        }
    }

    /** Cancels pending authentication or browser work and retires the current account. Keeps saved data. */
    @MainThread
    fun lock() {
        requireMain()
        prompt?.cancel()
        retire(UnlockState.LOCKED)
    }

    private fun retire(next: UnlockState) {
        val entry = current
        current = null
        entry?.timer?.cancel()
        entry?.detach?.invoke()
        entry?.account?.close()
        status.value = next
    }

    private fun requireMain() = check(Looper.myLooper() == Looper.getMainLooper()) {
        "Use ProtectedAccount on the main thread"
    }
}

// Bounded lock striping also covers a new ProtectedAccount for the same
// slot while an old owner's last credential callback is still running.
private val slotLocks = Array(64) { Any() }

// A retired account never gains access to a subsequent unlock, even for the same slot.
internal class UnlockStore(private val disk: Any = Any(), private val now: () -> Long) : CredentialStore, Closeable {
    private var expires = 0L
    private var storage: CredentialStore? = null
    private var destroy: () -> Unit = {}
    private var closed = false
    private val devices = mutableSetOf<Closeable>()
    @Volatile var onClose: () -> Unit = {}

    @Synchronized fun activate(store: CredentialStore, lifetime: Long, wipe: () -> Unit) {
        if (closed || storage != null) {
            wipe()
            throw UnlockException(UnlockFailure.LOCKED)
        }
        expires = now() + lifetime
        storage = store
        destroy = wipe
    }

    @Synchronized fun available(browser: Boolean = false): Boolean =
        !closed && if (storage == null) browser else now() < expires

    @Synchronized private fun active(): CredentialStore {
        if (!available()) throw UnlockException(UnlockFailure.LOCKED)
        return checkNotNull(storage)
    }

    override fun load() = synchronized(disk) { active().load() }
    override fun save(record: ByteArray) = synchronized(disk) { active().save(record) }
    override fun clear() = synchronized(disk) { active().clear() }

    @Synchronized fun track(device: Closeable) {
        if (!available()) {
            device.close()
            throw WendyException(Failure.CLOSED)
        }
        devices.add(device)
    }

    @Synchronized fun release(device: Closeable) { devices.remove(device) }

    override fun close() {
        val open = synchronized(this) {
            if (closed) return
            closed = true
            storage = null
            destroy()
            destroy = {}
            devices.toList().also { devices.clear() }
        }
        open.forEach { it.close() }
        onClose()
        onClose = {}
    }
}
