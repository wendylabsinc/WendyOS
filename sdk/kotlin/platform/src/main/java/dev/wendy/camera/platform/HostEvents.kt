package dev.wendy.camera.platform

import kotlinx.coroutines.*
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.flow
import org.json.JSONArray
import org.json.JSONObject

/**
 * Messages for the interactive host. Match log and camera messages to both the current
 * session and stream before updating the UI. Independent previews use their own queues.
 */
sealed interface HostEvent {
    data class OpenBrowser(val url: String) : HostEvent
    data class SignedIn(val payload: String) : HostEvent
    data object AccountChanged : HostEvent
    data class SignInFailed(val message: String) : HostEvent
    data class Log(val session: Long, val stream: Long, val entry: JSONObject) : HostEvent
    data class LogFailed(val session: Long, val stream: Long, val message: String) : HostEvent
    data class Camera(val session: Long, val stream: Long, val payload: JSONObject) : HostEvent
    data class Failure(val message: String) : HostEvent
}

private fun JSONObject.event(): HostEvent? {
    return when (integer("Kind")) {
        1L -> HostEvent.OpenBrowser(requiredString("Text"))
        2L -> HostEvent.SignedIn(requiredString("Text"))
        3L -> HostEvent.SignInFailed(optString("Text"))
        4L -> HostEvent.Log(integer("Session"), integer("Stream"), getJSONObject("Log"))
        5L -> HostEvent.LogFailed(integer("Session"), integer("Stream"), optString("Text"))
        in 6L..9L -> HostEvent.Camera(integer("Session"), integer("Stream"), this)
        10L -> HostEvent.Failure(optString("Text"))
        11L -> HostEvent.AccountChanged
        else -> null
    }
}

/**
 * Collect once in the application scope and route events to interested screens.
 * Collection reserves the host's single ordered queue across account and device changes.
 * A second concurrent collector or a shut-down host throws [IllegalStateException].
 *
 * Cancellation wakes the native wait and releases the reader. Transport and decoding
 * exceptions end collection. Sign-in and stream failures arrive as [HostEvent] values
 * and leave the reader running.
 */
fun PreviewTransport.hostEvents(): Flow<HostEvent> = flow {
    coroutineScope {
        ensureActive()
        val id = withContext(NonCancellable) { call("EventReaderCreate") }.integer("event reader")
        check(id > 0L) { "Host event reader unavailable" }
        val interrupt = launch(start = CoroutineStart.UNDISPATCHED) {
            try {
                awaitCancellation()
            } finally {
                withContext(NonCancellable) { call("EventReaderCancel", id) }
            }
        }
        try {
            while (isActive) {
                val ready = call("EventReaderWait", id) as? Boolean ?: invalid("event readiness")
                if (!ready) break
                ensureActive()
                val batch = call("EventReaderRead", id) as? JSONArray ?: invalid("event batch")
                for (index in 0 until batch.length()) {
                    ensureActive()
                    batch.row(index).event()?.let { emit(it) }
                }
            }
        } finally {
            interrupt.cancel()
        }
    }
}
