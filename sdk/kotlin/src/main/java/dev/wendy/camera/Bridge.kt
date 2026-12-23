package dev.wendy.camera

import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.NonCancellable
import kotlinx.coroutines.suspendCancellableCoroutine
import kotlinx.coroutines.withContext
import org.json.JSONObject
import kotlin.coroutines.resume
import kotlin.coroutines.resumeWithException

// Register cancellation before dispatch. A blocking JNI call cannot be interrupted by
// cancelling its Kotlin job alone. A reply that loses the handoff race still owns its handle.
internal suspend fun <T> nativeCall(
    cancel: () -> Unit,
    discard: (T) -> Unit = {},
    run: () -> T,
): T = suspendCancellableCoroutine { continuation ->
    continuation.invokeOnCancellation { cancel() }
    Dispatchers.IO.dispatch(continuation.context, Runnable {
        val value = try {
            run()
        } catch (error: Exception) {
            continuation.resumeWithException(error)
            return@Runnable
        }
        continuation.resume(value) { _, lost, _ -> discard(lost) }
    })
}

// Cancellation can win the dispatcher handoff even after Go commits a login.
// Keep the transition lock until the native worker finishes, so no subsequent
// identity change can be overtaken by a cancelled one.
internal suspend fun <T> nativeTransition(
    cancel: () -> Unit,
    abandon: suspend (T) -> Unit = {},
    run: () -> T,
): T {
    val finished = CompletableDeferred<Result<T>>()
    try {
        return nativeCall(cancel) {
            val result = runCatching(run)
            finished.complete(result)
            result.getOrThrow()
        }
    } catch (cancelled: CancellationException) {
        withContext(NonCancellable) {
            finished.await().onSuccess { reply ->
                try {
                    abandon(reply)
                } catch (error: CameraException) {
                    cancelled.addSuppressed(error)
                }
            }
        }
        throw cancelled
    }
}

internal object Bridge {
    init { System.loadLibrary("wendy") }

    private val transitions = setOf("begin", "complete", "restore", "signOut", "cancelLogin")

    private external fun start(): Long
    private external fun cancel(id: Long)
    private external fun call(id: Long, request: ByteArray): ByteArray?
    private external fun account(request: ByteArray, store: CredentialStoreCallbacks): ByteArray?
    private external fun next(handle: Long): Any?

    private fun failure(code: String?): Nothing {
        throw CameraException(Failure.entries.firstOrNull { it.code == code } ?: Failure.FAILED)
    }

    private fun decode(bytes: ByteArray?): JSONObject {
        val result = JSONObject(String(bytes ?: failure(null), Charsets.UTF_8))
        if (result.has("error")) failure(result.getString("error"))
        return result
    }

    suspend fun read(handle: Long): ByteArray = nativeCall(cancel = { close(handle) }) {
        val result = next(handle)
        result as? ByteArray ?: failure(result as? String)
    }

    suspend fun request(op: String, handle: Long = 0, args: JSONObject = JSONObject()): JSONObject {
        val bytes = args.put("op", op).put("handle", handle).toString().toByteArray()
        val id = start()
        if (op in transitions) {
            return nativeTransition(
                cancel = { cancel(id) },
                abandon = { reply ->
                    if (op == "begin") request("cancelLogin", handle, JSONObject().put("attempt", reply.getString("attempt")))
                },
            ) { decode(call(id, bytes)) }
        }
        return nativeCall(
            cancel = { cancel(id) },
            discard = { result -> if (result.has("handle")) close(result.getLong("handle")) },
        ) { decode(call(id, bytes)) }
    }

    fun create(settings: AccountSettings, store: CredentialStore?): Long {
        val request = JSONObject().put("op", "account").put("settings", settings.encode()).toString().toByteArray()
        return decode(if (store == null) call(0, request) else account(request, CredentialStoreCallbacks(store))).getLong("handle")
    }

    fun close(handle: Long) {
        decode(call(0, JSONObject().put("op", "close").put("handle", handle).toString().toByteArray()))
    }
}
