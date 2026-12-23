package dev.wendy.camera.platform

import java.io.File
import java.time.Instant
import kotlinx.coroutines.CoroutineStart
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.NonCancellable
import kotlinx.coroutines.awaitCancellation
import kotlinx.coroutines.cancelAndJoin
import kotlinx.coroutines.coroutineScope
import kotlinx.coroutines.currentCoroutineContext
import kotlinx.coroutines.ensureActive
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import org.json.JSONArray
import org.json.JSONObject

/**
 * Older notifications can lack an [id]. To locate an episode, match [recordingCampaign]
 * to [GalleryMetadata.campaign] and [recordingEventId] to [GalleryMetadata.notificationIds].
 */
data class InboxNotification(
    val id: String?,
    val organizationId: String,
    val createdAt: Instant,
    val title: String,
    val body: String,
    val deepLink: String?,
    val recordingEventId: String?,
    val recordingCampaign: String?,
)

/**
 * [mediaOnly] means only the manifest was requested. For a full lookup, [complete] is
 * false if some event data was unavailable. Missing labels may then be inconclusive.
 */
data class GalleryMetadata(
    val contentKinds: List<String>,
    val hasVisualMedia: Boolean,
    val types: List<String>,
    val labels: List<String>,
    val complete: Boolean,
    val mediaOnly: Boolean,
    val maximumCelsius: Double?,
    val campaign: String?,
    val notificationIds: List<String>,
)

/**
 * Read-only access through the host's signed-in runtime. Use the same [cacheDir] passed
 * to mobile initialization. Playback rejects files outside that directory. The caller
 * owns the returned video and audio files until playback and sharing finish.
 *
 * Host errors propagate to the caller. Invalid arguments or malformed media responses
 * throw [IllegalArgumentException].
 */
class HostMedia(private val transport: PreviewTransport, private val cacheDir: File) {
    /** Reads notifications for [account] in the order supplied by the host. */
    suspend fun inbox(account: String): List<InboxNotification> {
        require(account.isNotBlank()) { "Choose an account" }
        val rows = request("Inbox", account) as? JSONArray ?: invalid("inbox")
        return List(rows.length()) { index ->
            val row = rows.row(index)
            val time = row.opt("created_at") as? JSONObject ?: invalid("created_at")
            // Protobuf omits zero-valued timestamp components.
            val seconds = if (time.has("seconds")) time.integer("seconds") else 0L
            val nanos = if (time.has("nanos")) time.integer("nanos") else 0L
            require(seconds in -62135596800L..253402300799L && nanos in 0..999999999) { "Invalid notification time" }
            val metadata = if (row.has("metadata")) row.opt("metadata") as? JSONObject ?: invalid("metadata") else null
            InboxNotification(
                row.optionalString("notification_id"), row.requiredString("organization_id"),
                Instant.ofEpochSecond(seconds, nanos), row.optionalString("title").orEmpty(),
                row.optionalString("body").orEmpty(), row.optionalString("deep_link"),
                metadata?.optionalString("recording_event_id"), metadata?.optionalString("recording_campaign"),
            )
        }
    }

    /** Request only manifest content when filtering without event labels or evidence. */
    suspend fun gallery(selector: String, episode: String, mediaOnly: Boolean = false): GalleryMetadata {
        require(selector.isNotBlank() && episode.isNotBlank()) { "Missing recording identity" }
        val operation = if (mediaOnly) "GalleryMedia" else "GalleryMetadata"
        val row = request(operation, selector, episode) as? JSONObject ?: invalid("gallery")
        return GalleryMetadata(
            row.strings("contentKinds"), row.boolean("hasVisualMedia"), row.strings("types"),
            row.strings("labels"), row.boolean("complete"), mediaOnly,
            if (row.has("maximumCelsius")) row.decimal("maximumCelsius") else null,
            row.optionalString("campaign"), if (row.has("notificationIDs")) row.strings("notificationIDs") else emptyList(),
        )
    }

    /**
     * Loads [episode] without replacing the host's selected device. Pass [selector] and
     * [requiresMTLS] from the device that made the recording. Cancellation interrupts
     * only this download. A paused host can refuse access with [IllegalStateException].
     */
    suspend fun playback(selector: String, episode: String, requiresMTLS: Boolean): RecordingPlayback = coroutineScope {
        require(selector.isNotBlank() && episode.isNotBlank()) { "Missing recording identity" }
        ensureActive()
        val id = withContext(NonCancellable) { transport.call("BeginRecordingRead") }.integer("recording handle")
        check(id > 0) { "Recording access is paused. Refresh to try again." }
        // A native read can block on I/O. Its owner must interrupt it before waiting for completion.
        val release = launch(start = CoroutineStart.UNDISPATCHED) {
            try {
                awaitCancellation()
            } finally {
                withContext(NonCancellable) { transport.call("EndRecordingRead", id) }
            }
        }
        try {
            loadPlayback("PlayRecording", id, selector, requiresMTLS, episode)
        } finally {
            withContext(NonCancellable) { release.cancelAndJoin() }
        }
    }

    /** Loads [episode] over an existing connection. The host keeps ownership of [session]. */
    suspend fun connectedPlayback(session: Long, episode: String): RecordingPlayback {
        require(session != 0L && episode.isNotBlank()) { "Missing recording identity" }
        return loadPlayback("VisualEpisode", session, episode)
    }

    // Decoding points, images and canonical cache paths can be expensive on a UI caller.
    private suspend fun loadPlayback(method: String, vararg args: Any?): RecordingPlayback =
        withContext(Dispatchers.IO) { decodePlayback(request(method, *args), cacheDir) }

    private suspend fun request(method: String, vararg args: Any?): Any? {
        currentCoroutineContext().ensureActive()
        val result = transport.call(method, *args)
        currentCoroutineContext().ensureActive()
        return result
    }
}
