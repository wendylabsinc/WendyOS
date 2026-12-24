package dev.wendy.kit

import android.util.Base64
import java.io.Closeable
import java.io.IOException
import java.util.concurrent.atomic.AtomicBoolean
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.currentCoroutineContext
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.flow
import kotlinx.coroutines.isActive
import org.json.JSONObject

/** An aggregate app on the connected device. [isRunning] includes multi-service apps. */
data class InstalledApp(val id: String, val version: String, val isRunning: Boolean)

/**
 * Recovery choices for [WendyException] and [CameraView].
 * @property code Machine-readable reason. Prefer matching the enum in Kotlin.
 */
enum class Failure(val code: String) {
    /** Wendy credentials need attention. Offer interactive sign-in. */
    SIGN_IN("signIn"),
    /** Transport failed or timed out. Offer a reconnect using the same account. */
    DISCONNECTED("disconnected"),
    /** The camera producer restarted. Reopen the subscription with a fresh decoder. */
    RESTART("restart"),
    /** The resource closed or its owner changed. Stop using the old reference. */
    CLOSED("closed"),
    /** The device needs credentials for the upstream camera. Check camera setup. */
    CAMERA_CREDENTIALS("cameraCredentials"),
    /** More than one device or camera matched. Ask for an explicit selection. */
    AMBIGUOUS("ambiguous"),
    /** The selected resource disappeared. Refresh the picker. */
    MISSING("missing"),
    /** Check configuration, callback or request parameters before retrying. */
    INVALID("invalid"),
    /** A credential store operation failed. Saved state may be unavailable or stale. */
    STORAGE("storage"),
    /** The failure has no more specific classification. */
    FAILED("failed"),
}

/**
 * A failed SDK operation. Handle [reason] rather than parsing the exception message.
 * Coroutine cancellation propagates separately as [kotlinx.coroutines.CancellationException].
 */
class WendyException(val reason: Failure) : IOException(reason.code)

/**
 * A camera listed by [Device.cameras].
 * @property id Stable identifier on this device, independent of its current camera number.
 * @property name Display label. It can be empty or shared by multiple cameras.
 */
data class Camera(val id: String, val name: String)

/**
 * A Cloud device listed by [WendyClient.assets].
 * @property id Inventory identifier to pass to [WendyClient.connect].
 * @property name Display label. It need not be unique.
 */
data class Asset(val id: String, val name: String)

/**
 * One verified connection, normally opened with [WendyClient.connect]. Multiple
 * readers can share the connection and close their subscriptions independently.
 * Native calls in suspending operations run on IO threads and report [WendyException].
 *
 * ```kotlin
 * account.connect(asset).use { device ->
 *     val camera = device.cameras().firstOrNull() ?: return@use
 *     device.video(camera).collect { chunk -> decoder.append(chunk) }
 * }
 * ```
 *
 * In Compose, keep the connection open for the lifetime of its [CameraView]s.
 */
class Device @JvmOverloads internal constructor(private val handle: Long, private val access: UnlockStore? = null) : Closeable {
    /** Entry point for an existing exported login. */
    companion object {
        /**
         * Connects to an [asset] ID using exported Wendy login JSON bytes for [tenant].
         * Treat [login] as a secret. The caller owns the array and the returned device.
         * Prefer [WendyClient.connect] for renewable credentials.
         *
         * @throws WendyException with [Failure.SIGN_IN] when credentials need renewal.
         */
        suspend fun connect(tenant: String, asset: String, login: ByteArray): Device {
            val args = JSONObject().put("tenant", tenant).put("asset", asset)
                .put("login", Base64.encodeToString(login, Base64.NO_WRAP))
            return Device(Bridge.request("connect", args = args).getLong("handle"))
        }
    }

    private val connected = MutableStateFlow(true)

    /**
     * Creates a camera inventory owned by [scope]. Keep one instance per picker
     * so collectors share lookups. Closing this device clears the inventory.
     */
    fun observeCameras(scope: CoroutineScope): Inventory<Camera> =
        Inventory(scope, connected, ::cameras)

    /** Lists cameras with stable IDs for H.264 playback. Thermal feeds are excluded. */
    suspend fun cameras(): List<Camera> {
        val rows = Bridge.request("list", handle).optJSONArray("cameras") ?: return emptyList()
        return List(rows.length()) { i ->
            val row = rows.getJSONObject(i)
            Camera(row.getString("id"), row.getString("name"))
        }
    }

    /** Lists apps over this device's authenticated connection. */
    suspend fun apps(): List<InstalledApp> {
        val rows = Bridge.request("apps", handle).optJSONArray("apps") ?: return emptyList()
        return List(rows.length()) { index ->
            val row = rows.getJSONObject(index)
            InstalledApp(row.getString("id"), row.getString("version"), row.getBoolean("running"))
        }
    }

    /** Starts [app] and waits for the agent to acknowledge startup. */
    suspend fun startApp(app: InstalledApp) {
        Bridge.request("startApp", handle, JSONObject().put("id", app.id))
    }

    /** Stops [app] without deleting its files or closing the device connection. */
    suspend fun stopApp(app: InstalledApp) {
        Bridge.request("stopApp", handle, JSONObject().put("id", app.id))
    }

    /**
     * Opens a subscription using a saved stable [id]. An empty ID selects the sole
     * compatible camera. Use [CameraStream.close] when finished, even after a failure.
     * @throws WendyException with [Failure.MISSING] or [Failure.AMBIGUOUS] if selection fails.
     */
    suspend fun open(id: String = ""): CameraStream =
        CameraStream(Bridge.request("open", handle, JSONObject().put("id", id)).getLong("handle"))

    /** Opens the selected [camera] by stable ID. The caller owns the subscription. */
    suspend fun open(camera: Camera): CameraStream = open(camera.id)

    /**
     * Cold stream of Annex B chunks. Each collector owns a new camera subscription.
     * A chunk may contain partial or multiple pictures. Do not conflate or drop chunks.
     * Cancelling collection releases only that subscription, including a blocked read.
     * Use a saved stable [id] or leave it empty for a single camera. A failure ends
     * collection with [WendyException]. Collect again for a fresh subscription.
     */
    fun video(id: String = ""): Flow<ByteArray> = flow {
        open(id).use { stream ->
            while (currentCoroutineContext().isActive) emit(stream.next())
        }
    }

    /** Streams [camera] by stable ID. Every collector owns an independent subscription. */
    fun video(camera: Camera): Flow<ByteArray> = video(camera.id)

    /** Cancels all subscriptions and pending lookups on this device. Safe to repeat. */
    override fun close() {
        if (connected.compareAndSet(expect = true, update = false)) {
            access?.release(this)
            Bridge.close(handle)
        }
    }
}

/**
 * Pull-based H.264 subscription from [Device.open]. Use [Device.video] when a
 * flow fits the consumer. Wrap direct reads in `use` to release the handle.
 */
class CameraStream internal constructor(private val handle: Long) : Closeable {
    private val reading = AtomicBoolean()

    /**
     * Suspends until an Annex B chunk arrives. The returned bytes belong to the
     * caller. Chunks may cross frame boundaries. Cancelling a read closes the stream.
     *
     * @throws IllegalStateException if another read is already in progress.
     * @throws WendyException when the stream ends or fails. Reopen to resume.
     */
    suspend fun next(): ByteArray {
        check(reading.compareAndSet(false, true)) { "Only one reader is allowed per camera stream" }
        return try {
            Bridge.read(handle)
        } finally {
            reading.set(false)
        }
    }

    /** Interrupts a pending read without closing the device or other readers. Safe to repeat. */
    override fun close() = Bridge.close(handle)
}
