package dev.wendy.camera.platform

import kotlinx.coroutines.currentCoroutineContext
import kotlinx.coroutines.delay
import kotlinx.coroutines.ensureActive
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import org.json.JSONObject

/**
 * [fraction] is in 0..1, or null for indeterminate progress. [operationId] identifies
 * one install stream on this connection. Check [error] and [restartRequired] when
 * [running] becomes false before presenting a successful outcome.
 */
data class OSUpdateProgress(
    val running: Boolean,
    val phase: String,
    val fraction: Float?,
    val restartRequired: Boolean,
    val error: String,
    val operationId: String?,
) {
    companion object {
        /** Reads the host snapshot, treating a missing install as idle. */
        fun parse(snapshot: JSONObject?): OSUpdateProgress {
            val install = snapshot?.optJSONObject("install") ?: JSONObject()
            val status = snapshot?.optJSONObject("status") ?: JSONObject()
            val percent = install.optLong("percent", -1)
            val restart = status.optJSONObject("engineStatus")?.optJSONObject("pending") != null ||
                install.optBoolean("rebootRequired") &&
                (status.optString("createdAtUnix").toLongOrNull() ?: 0L) <= install.optLong("baseline")
            return OSUpdateProgress(
                install.optBoolean("active"), install.optString("phase"),
                if (percent in 0..100) percent / 100f else null, restart, install.optString("error"),
                install.optString("id").takeIf { it.isNotBlank() },
            )
        }
    }
}

/**
 * The host can omit device status during an active transfer, leaving [targetVersion]
 * and [connector] empty. [statusDetails] and [installDetails] return independent JSON
 * copies for diagnostics.
 */
class OSUpdateSnapshot internal constructor(source: JSONObject) {
    val progress = OSUpdateProgress.parse(source)
    private val status = source.getJSONObject("status").toString()
    private val install = source.getJSONObject("install").toString()
    val targetVersion = source.getJSONObject("status").optString("newOsVersion")
    val connector = source.getJSONObject("status").optJSONObject("engineStatus")?.optString("connector").orEmpty()
    fun statusDetails() = JSONObject(status)
    fun installDetails() = JSONObject(install)
}

/**
 * Tracks OS updates for a single host connection. Keep one instance per [session].
 * In Compose collect [state] with `collectAsStateWithLifecycle()` and resume observation
 * when the screen becomes active.
 *
 * ```kotlin
 * val progress = updates.refresh().progress
 * if (progress.running) progress.operationId?.let { updates.follow(it) }
 * ```
 *
 * Only [install] starts a transfer. Cancelling [follow] stops observation. Disconnecting
 * can interrupt the transfer itself. After reconnecting check the agent's persisted outcome.
 */
class OSUpdates(private val transport: PreviewTransport, private val session: Long) {
    init { require(session != 0L) { "Select a device first" } }

    private val lock = Mutex()
    private val latest = MutableStateFlow<OSUpdateSnapshot?>(null)

    /** Last successful reply, initially null. A failed request throws and leaves this value intact. */
    val state: StateFlow<OSUpdateSnapshot?> = latest.asStateFlow()

    /** Queries current status once, including any install started earlier on this connection. */
    suspend fun refresh(): OSUpdateSnapshot = request("", false)

    /**
     * Starts an install from an HTTP or HTTPS artifact URL. Call only in response to a
     * user action. If the result is uncertain, [refresh] before attempting another install.
     */
    suspend fun install(artifact: String): OSUpdateSnapshot {
        require(artifact.isNotBlank()) { "Missing OS artifact" }
        return request(artifact.trim(), true)
    }

    private suspend fun request(artifact: String, start: Boolean): OSUpdateSnapshot = lock.withLock {
        currentCoroutineContext().ensureActive()
        val reply = transport.call("MobileOSUpdate", session, artifact, start)
        require(reply is JSONObject) { "Invalid OS update response" }
        val snapshot = OSUpdateSnapshot(reply)
        currentCoroutineContext().ensureActive()
        latest.value = snapshot
        snapshot
    }

    /**
     * Refreshes [state] every three seconds until [operationId] finishes or is replaced.
     * Transport failures propagate to the caller. Inspect [OSUpdateProgress.error] for
     * errors reported by the installer itself.
     */
    suspend fun follow(operationId: String) {
        require(operationId.isNotBlank())
        while (true) {
            val progress = state.value?.progress ?: refresh().progress
            if (!progress.running || progress.operationId != operationId) return
            delay(3_000)
            if (state.value?.progress?.operationId != operationId) return
            refresh()
        }
    }
}
