package dev.wendy.kit

import java.util.Base64
import java.util.concurrent.atomic.AtomicBoolean
import kotlinx.coroutines.*
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.flow
import org.json.JSONArray
import org.json.JSONObject

/**
 * Adapter for an Android app that already runs the Wendy mobile runtime. Pass
 * `PreviewTransport(backend::call)` to reuse its account, connections and foreground state.
 *
 * Implementations must move blocking native work off the main thread and allow cancellation
 * calls to run while a read is blocked. Serializing all calls on one thread can deadlock.
 */
fun interface PreviewTransport {
    /**
     * Return the decoded native reply value (JSON container, primitive or null).
     * Throw the host exception for a failed call so callers can handle identity recovery.
     */
    suspend fun call(method: String, vararg arguments: Any?): Any?
}

/**
 * Opens one independent preview for the lifetime of [block]. Pass the [selector] and
 * [requiresMTLS] reported for the chosen device. Call [PreviewSession.cameras] first
 * to establish the connection.
 *
 * ```kotlin
 * transport.withPreview(device.selector, device.requiresMTLS) {
 *     val camera = cameras().firstOrNull { it.id == selectedId } ?: return@withPreview
 *     frames(camera.id).collect { batch ->
 *         for (frame in batch) if (frame is PreviewFrame.Video) player.append(frame.bytes)
 *     }
 * }
 * ```
 *
 * Collect inside a lifecycle-aware coroutine. Leaving the block releases the handle
 * even on failure. Cancellation interrupts a pending native read. A paused host can
 * reject a new preview with [IllegalStateException].
 */
suspend fun <T> PreviewTransport.withPreview(
    selector: String,
    requiresMTLS: Boolean,
    block: suspend PreviewSession.() -> T,
): T = coroutineScope {
    ensureActive()
    val handle = withContext(NonCancellable) { call("PreviewCreate") }.integer("preview handle")
    check(handle > 0L) { "Connection paused" }
    val interrupt = launch(start = CoroutineStart.UNDISPATCHED) {
        try {
            awaitCancellation()
        } finally {
            withContext(NonCancellable) { call("PreviewCancel", handle) }
        }
    }
    val preview = PreviewSession(this@withPreview, handle, selector, requiresMTLS, interrupt)
    try {
        ensureActive()
        preview.block()
    } finally {
        withContext(NonCancellable) {
            preview.retire()
            interrupt.cancelAndJoin()
            call("PreviewClose", handle)
        }
    }
}

/** Select by stable [id]. A display [name] may be shared by several cameras. */
data class PreviewCamera(val id: String, val name: String, val thermal: Boolean, val topic: String?)

/** Local setup time precedes the HTTP request and is independent of the viewer payload. */
class PreviewThermalRead internal constructor(val frames: JSONObject, val setupMillis: Long) {
    /** Use elapsed times from one monotonic clock. Keep all transport and delivery delays. */
    fun requestStart(callStart: Long, callEnd: Long): Long {
        require(callStart <= callEnd && setupMillis in 0..(callEnd - callStart)) { "Invalid thermal read timing" }
        return callStart + setupMillis
    }
}

/** One item from a batch returned by [PreviewSession.frames]. Treat its contents as read-only. */
sealed interface PreviewFrame {
    /** Annex B data may split or combine pictures. Deliver in order to CameraPlayer. */
    class Video(val bytes: ByteArray) : PreviewFrame
    /** A complete JPEG image. Decode it off the UI thread. */
    class Image(val bytes: ByteArray) : PreviewFrame
    /** Packed RGBA pixels with the native thermal metadata, including any temperature summary. */
    class Thermal(val width: Int, val height: Int, val rgba: ByteArray, val metadata: JSONObject) : PreviewFrame
}

/** Valid only inside [withPreview]. Open a new preview for each simultaneous stream. */
class PreviewSession internal constructor(
    private val transport: PreviewTransport,
    private val handle: Long,
    private val selector: String,
    private val requiresMTLS: Boolean,
    private val interrupt: Job,
) {
    private val active = AtomicBoolean(true)
    private val streaming = AtomicBoolean(false)

    internal fun retire() { active.set(false) }

    private suspend fun request(method: String, vararg args: Any?): Any? {
        check(active.get()) { "Preview is closed" }
        return transport.call(method, handle, *args)
    }

    /** Connects to the selected device and lists cameras with a stable ID. */
    suspend fun cameras(): List<PreviewCamera> =
        request("PreviewCameras", selector, requiresMTLS).rows().mapNotNull { row ->
            val id = row.optString("stable_id").takeIf(String::isNotBlank) ?: return@mapNotNull null
            PreviewCamera(id, row.optString("name").ifBlank { "Camera" }, row.optJSONObject("thermal") != null,
                row.optString("topic").takeIf(String::isNotBlank))
        }

    /** Returns the connected device's app container records in the host JSON format. */
    suspend fun apps(): List<JSONObject> = request("PreviewApps").rows()

    /** Returns the device's sensor pairing records in the host JSON format. */
    suspend fun sensorPairings(): List<JSONObject> =
        (request("PreviewSensorPairings") as? JSONObject)?.optJSONArray("Items").rows()

    /** Reads a single snapshot from the device's thermal viewer app. */
    suspend fun thermalFrames(): JSONObject = request("ThermalFrames") as? JSONObject ?: JSONObject()

    /** Reads one snapshot with locally measured setup time for freshness-sensitive displays. */
    suspend fun thermalRead(): PreviewThermalRead {
        val result = request("ThermalRead") as JSONObject
        return PreviewThermalRead(result.getJSONObject("Frames"), result.getLong("SetupMillis"))
    }

    /**
     * Starts playback of [cameraId] on collection. Collect once per preview, keeping
     * each batch in order. Dropping or conflating video chunks can corrupt a picture.
     *
     * A retired stream completes normally. Camera errors throw [IllegalStateException].
     * Measure stalls separately because a read can wait indefinitely for the next event.
     * For a retry or a camera change, open a new [withPreview] scope.
     */
    fun frames(cameraId: String): Flow<List<PreviewFrame>> = flow {
        check(active.get()) { "Preview is closed" }
        check(streaming.compareAndSet(false, true)) { "A preview can only be streamed once" }
        coroutineScope {
            // A timeout or lifecycle cancellation can target just this collection.
            // Wake the blocking JNI read even when withPreview itself stays alive.
            val watcher = launch(start = CoroutineStart.UNDISPATCHED) {
                try {
                    awaitCancellation()
                } finally {
                    interrupt.cancel()
                }
            }
            try {
                request("PreviewPlay", cameraId)
                while (true) {
                    val events = request("PreviewWait")
                    ensureActive()
                    if (events == null) break
                    require(events is JSONArray) { "Invalid preview event batch" }
                    if (events.length() == 0) break
                    val frames = buildList {
                        for (index in 0 until events.length()) {
                            val event = requireNotNull(events.optJSONObject(index)) { "Invalid preview event" }
                            decode(event)?.let { add(it) }
                        }
                    }
                    if (frames.isNotEmpty()) emit(frames)
                }
            } finally {
                watcher.cancel()
            }
        }
    }

    private fun decode(event: JSONObject): PreviewFrame? = when (event.integer("Kind")) {
        6L -> PreviewFrame.Video(event.bytes("Bytes"))
        7L -> error(event.optString("Text").ifBlank { "Camera stream interrupted" })
        8L -> PreviewFrame.Image(event.bytes("Bytes"))
        9L -> {
            val frame = event.getJSONObject("Thermal")
            val width = frame.dimension("Width")
            val height = frame.dimension("Height")
            val rgba = frame.bytes("RGBA")
            require(rgba.size == width * height * 4) { "Invalid thermal image" }
            PreviewFrame.Thermal(width, height, rgba, frame)
        }
        else -> null
    }

    private fun JSONObject.dimension(name: String): Int =
        integer(name).takeIf { it in 1L..1024L }?.toInt() ?: invalid(name)

    private fun JSONObject.bytes(name: String) = Base64.getDecoder().decode(requiredString(name))

    private fun Any?.rows(): List<JSONObject> =
        if (this is JSONArray) (0 until length()).mapNotNull(::optJSONObject) else emptyList()
}
