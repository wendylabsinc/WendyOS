package dev.wendy.camera

import android.content.Context
import android.media.MediaCodec
import android.media.MediaFormat
import android.os.Handler
import android.os.HandlerThread
import android.os.Looper
import android.os.SystemClock
import android.view.Surface
import android.view.SurfaceHolder
import android.view.SurfaceView
import java.io.Closeable
import java.nio.ByteBuffer
import java.util.concurrent.atomic.AtomicBoolean
import java.util.concurrent.atomic.AtomicInteger
import kotlinx.coroutines.flow.StateFlow

/**
 * Receives keyframes for calibration. The decoder thread checks [enabled] before delivering each
 * IDR picture. Keep both callbacks quick and thread-safe. An exception fails playback.
 */
interface KeyframeSink {
    val enabled: Boolean

    /**
     * [sps] and [pps] are raw NAL units. [accessUnit] contains Annex B start codes.
     * Treat the arrays as read-only. Copy them before handing them to asynchronous work.
     */
    fun acceptH264(sps: ByteArray, pps: ByteArray, accessUnit: ByteArray, width: Int, height: Int)
}

/**
 * A [SurfaceView] that decodes one live Annex B H.264 stream. Create it on the main
 * thread and feed ordered chunks to [append]. The owner manages the network stream.
 *
 * Losing the surface releases the decoder. Playback can resume on a new surface once
 * the stream supplies parameter sets and a keyframe. Call [close] when discarding the view.
 *
 * In Compose, create the player in `AndroidView` and release it when it leaves composition.
 * Use `rememberUpdatedState` for callbacks captured by the factory that can change later.
 *
 * ```kotlin
 * val reportError by rememberUpdatedState(onError)
 * AndroidView(
 *     factory = { context -> CameraPlayer(context, failed = { reportError(it) }) },
 *     onReset = null,
 *     onRelease = { it.close() },
 * )
 * ```
 *
 * @param failed Called on the main thread after a decoder error. A later keyframe with
 * fresh parameter sets can restore playback.
 * @param resized Called on the main thread with the picture width and height in pixels
 * as the decoder is configured. Use these to update the view's aspect ratio.
 */
class CameraPlayer @JvmOverloads constructor(
    context: Context,
    private val failed: (String) -> Unit = {},
    private val resized: (Int, Int) -> Unit = { _, _ -> },
) : SurfaceView(context), SurfaceHolder.Callback, Closeable {
    private val tracker = PlaybackTracker()

    /**
     * Current display health. In Compose use `playback.collectAsStateWithLifecycle()`
     * and show a live indicator only for [PlaybackPhase.PLAYING].
     */
    val playback: StateFlow<PlaybackState> get() = tracker.state

    /**
     * Elapsed realtime in milliseconds at the last decoder submission, or at surface
     * start while waiting for the first one. Read on the main thread. Null while idle or closed.
     */
    val progressAtMillis: Long? get() = tracker.progress

    private val main = Handler(Looper.getMainLooper())
    private var generation = 0L
    private var decoderGeneration = 0L
    private var armed = false
    private val expiry = Runnable {
        armed = false
        armDeadline()
    }

    // Re-evaluate the original deadline once. Incoming frames advance the deadline
    // without queueing a new delayed task per frame.
    private fun armDeadline() {
        if (armed || closed.get()) return
        val delay = tracker.refresh(SystemClock.elapsedRealtime()) ?: return
        armed = main.postDelayed(expiry, delay)
    }

    private fun invalidatePlayback() {
        generation++
        main.removeCallbacks(expiry)
        armed = false
    }

    private val thread = HandlerThread("WendyCamera").apply { start() }
    private val worker = Handler(thread.looper)
    private val closed = AtomicBoolean(false)
    private val queued = AtomicInteger(0)
    private var parser = AnnexBParser()
    private var accessUnits = H264AccessUnits()

    /**
     * Called on the decoder thread after submitting output to the surface. Use the
     * presentation timestamp in microseconds to match [onFrameRendered]. Return promptly.
     * Throwing here fails playback. A submission alone cannot confirm presentation.
     */
    @Volatile var onFrameSubmitted: ((presentationTimeUs: Long) -> Unit)? = null

    /**
     * Main-thread presentation report for the current decoder and surface. The first value
     * is the frame timestamp in microseconds. The second is the render time on the
     * `System.nanoTime()` clock. Android may delay or omit these reports.
     */
    @Volatile var onFrameRendered: ((presentationTimeUs: Long, nanoTime: Long) -> Unit)? = null
    @Volatile private var codec: MediaCodec? = null
    private var surface: Surface? = null
    private var sps: ByteArray? = null
    private var pps: ByteArray? = null
    private var waitingForKeyframe = true

    /** Set to null when calibration ends. A worker callback may already be in progress. */
    @Volatile var calibration: KeyframeSink? = null

    private val drainOutput = object : Runnable {
        override fun run() {
            val decoder = codec ?: return
            try { drain(decoder) }
            catch (e: Exception) { decoderFailed(e); return }
            if (!closed.get()) worker.postDelayed(this, 10)
        }
    }
    init { holder.addCallback(this) }
    override fun surfaceCreated(holder: SurfaceHolder) = startPlayback()

    /** Begin a fresh stream on the current surface, discarding any queued frames. */
    fun startPlayback(recovering: Boolean = false) {
        if (closed.get() || !holder.surface.isValid) return
        invalidatePlayback()
        val active = generation
        tracker.start(SystemClock.elapsedRealtime(), System.nanoTime(), recovering)
        armDeadline()
        worker.post {
            resetStream()
            decoderGeneration = active
            surface = holder.surface
        }
    }

    /** Stop rendering until the next start without releasing the view. */
    fun pausePlayback() {
        if (closed.get()) return
        invalidatePlayback()
        tracker.stop()
        worker.post { resetStream(); surface = null }
    }

    private fun decoderFailed(error: Exception) {
        val active = decoderGeneration
        resetStream()
        main.post {
            if (!closed.get() && active == generation) {
                tracker.fail()
                failed(error.message ?: "Camera playback failed")
            }
        }
    }

    override fun surfaceChanged(holder: SurfaceHolder, format: Int, width: Int, height: Int) {}
    override fun surfaceDestroyed(holder: SurfaceHolder) = pausePlayback()

    /**
     * Queues [bytes] without waiting for decoding. Call from one producer in stream order.
     * Chunks may split pictures. Leave the array untouched after calling.
     *
     * On overload the player drops data and waits for a new keyframe and parameter sets.
     * Calls after [close] are ignored.
     */
    fun append(bytes: ByteArray) {
        if (closed.get()) return
        if (queued.incrementAndGet() > 64) { queued.decrementAndGet(); worker.post { resetStream() }; return }
        worker.post {
            try { if (!closed.get()) parser.append(bytes).forEach(::nal) }
            catch (e: Exception) { decoderFailed(e) }
            finally { queued.decrementAndGet() }
        }
    }
    private fun nal(nal: ByteArray) {
        if (nal.isEmpty()) return
        // MediaCodec requires a complete access unit, not one buffer per slice.
        // Flush the previous picture before replacing its parameter sets.
        accessUnits.append(nal)?.let(::frame)
        when (nal[0].toInt() and 31) {
            7 -> { if (sps != null && !sps!!.contentEquals(nal)) releaseCodec(); sps = nal; return }
            8 -> { if (pps != null && !pps!!.contentEquals(nal)) releaseCodec(); pps = nal; return }
        }
    }
    private fun frame(frame: ByteArray) {
        if (surface == null || sps == null || pps == null) return
        val keyframe = frame[4].toInt() and 31 == 5
        if (waitingForKeyframe && !keyframe) return
        if (keyframe) calibration?.takeIf { it.enabled }?.let { frames -> h264Dimensions(sps!!).let { frames.acceptH264(sps!!, pps!!, frame, it.width, it.height) } }
        if (codec == null) {
            val dimensions = h264Dimensions(sps!!)
            val active = decoderGeneration
            main.post { if (!closed.get() && active == generation) resized(dimensions.width, dimensions.height) }
            val format = MediaFormat.createVideoFormat("video/avc", dimensions.width, dimensions.height).apply {
                setByteBuffer("csd-0", ByteBuffer.wrap(byteArrayOf(0,0,0,1) + sps!!))
                setByteBuffer("csd-1", ByteBuffer.wrap(byteArrayOf(0,0,0,1) + pps!!))
                setInteger(MediaFormat.KEY_MAX_INPUT_SIZE, 4 * 1024 * 1024)
            }
            val decoder = MediaCodec.createDecoderByType("video/avc")
            try {
                decoder.configure(format, surface, null, 0)
                decoder.setOnFrameRenderedListener({ source, pts, time ->
                    if (!closed.get() && active == generation && codec === source && holder.surface.isValid) {
                        tracker.render(time, System.nanoTime(), SystemClock.elapsedRealtime())
                        armDeadline()
                        onFrameRendered?.invoke(pts, time)
                    }
                }, main)
                decoder.start()
                codec = decoder
                worker.post(drainOutput)
            }
            catch (e: Exception) { decoder.release(); throw e }
        }
        val decoder = codec ?: return
        drain(decoder)
        val index = decoder.dequeueInputBuffer(10000)
        if (index < 0) { waitingForKeyframe = true; return }
        val buffer = decoder.getInputBuffer(index)!!
        if (frame.size > buffer.capacity()) throw IllegalArgumentException("Camera frame exceeds decoder capacity")
        buffer.clear(); buffer.put(frame)
        decoder.queueInputBuffer(index, 0, frame.size, System.nanoTime() / 1000, 0)
        waitingForKeyframe = false
        drain(decoder)
    }
    private fun drain(decoder: MediaCodec) {
        val info = MediaCodec.BufferInfo()
        repeat(16) {
            val index = decoder.dequeueOutputBuffer(info, 0)
            if (index >= 0) {
                decoder.releaseOutputBuffer(index, true)
                val active = decoderGeneration
                val submitted = SystemClock.elapsedRealtime()
                main.post {
                    if (!closed.get() && active == generation && codec === decoder) {
                        tracker.submit(submitted, SystemClock.elapsedRealtime())
                        armDeadline()
                    }
                }
                onFrameSubmitted?.invoke(info.presentationTimeUs)
            } else if (index == MediaCodec.INFO_TRY_AGAIN_LATER) return
        }
    }
    private fun releaseCodec() {
        worker.removeCallbacks(drainOutput)
        val decoder = codec
        codec = null
        waitingForKeyframe = true
        // A surface loss can put MediaCodec into its error state before release.
        decoder?.release()
    }
    private fun resetStream() { releaseCodec(); parser = AnnexBParser(); accessUnits = H264AccessUnits(); sps = null; pps = null }

    /**
     * Permanently stops this player. Safe to call more than once. Worker cleanup runs
     * asynchronously, so a submission or calibration callback can finish after this returns.
     */
    override fun close() {
        if (closed.compareAndSet(false, true)) {
            val finish = Runnable { invalidatePlayback(); tracker.stop(closed = true) }
            if (Looper.myLooper() == main.looper) finish.run() else main.post(finish)
            worker.post {
                try {
                    onFrameSubmitted = null
                    onFrameRendered = null
                    calibration = null
                    surface = null
                    releaseCodec()
                } finally {
                    thread.quitSafely()
                }
            }
        }
    }
}
