package dev.wendy.camera

import android.os.SystemClock
import android.view.SurfaceHolder
import androidx.compose.runtime.*
import androidx.compose.ui.Modifier
import androidx.compose.ui.viewinterop.AndroidView
import androidx.lifecycle.Lifecycle
import androidx.lifecycle.compose.LocalLifecycleOwner
import androidx.lifecycle.repeatOnLifecycle
import kotlinx.coroutines.*
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow

/** One state per CameraView. Observe playback with collectAsStateWithLifecycle. */
@Stable
class CameraViewState {
    private var owner: Any? = null
    private val mutable = MutableStateFlow(PlaybackState())
    /** Latest presentation state. Returns to [PlaybackPhase.IDLE] when detached. */
    val playback: StateFlow<PlaybackState> = mutable.asStateFlow()

    internal fun attach(token: Any) {
        owner = token
        mutable.value = PlaybackState()
    }

    internal fun update(token: Any, value: PlaybackState) {
        if (owner === token) mutable.value = value
    }

    internal suspend fun observe(
        token: Any,
        source: StateFlow<PlaybackState>,
        read: suspend () -> Unit,
    ) = coroutineScope {
        val observer = launch(start = CoroutineStart.UNDISPATCHED) {
            source.collect { update(token, it) }
        }
        try {
            read()
        } finally {
            observer.cancel()
        }
    }

    internal fun detach(token: Any) {
        if (owner !== token) return
        owner = null
        mutable.value = PlaybackState()
    }
}

/** Remembers a playback observer for a single [CameraView] at this composition site. */
@Composable
fun rememberCameraViewState(): CameraViewState = remember { CameraViewState() }

private class SurfaceLease(val player: CameraPlayer)

/**
 * Displays the selected [camera] from [device] while the surface exists and
 * the host lifecycle is at least STARTED. Changing the selection closes this
 * subscription. Other views can continue using the same connection.
 *
 * ```kotlin
 * val state = rememberCameraViewState()
 * CameraView(device, camera, state = state) { reason -> showError(reason) }
 * ```
 *
 * @param modifier Layout and appearance of the video surface.
 * @param onResolution Receives decoded width and height in pixels on the UI thread.
 * @param state One observer per view. Collect [CameraViewState.playback] for status.
 * @param reconnectOnStall Reopen after 15 seconds without decoder output. This does
 * not retry connection or authorization errors.
 * @param onFailure Receives playback and subscription failures on the UI thread.
 */
@Composable
fun CameraView(
    device: Device,
    camera: Camera,
    modifier: Modifier = Modifier,
    onResolution: (width: Int, height: Int) -> Unit = { _, _ -> },
    state: CameraViewState = rememberCameraViewState(),
    reconnectOnStall: Boolean = false,
    onFailure: (Failure) -> Unit,
) = CameraView(
    device, camera.id, modifier, onResolution, state, reconnectOnStall, onFailure,
)

/**
 * Displays a saved stable [cameraId]. Pass an empty string only for a sole camera.
 * The caller owns [device]. Leaving composition or stopping the lifecycle releases
 * the subscription. Changing [state] or [reconnectOnStall] starts a fresh one.
 *
 * [onResolution] and [onFailure] run on the UI thread. A missing presentation
 * callback for three seconds marks playback stalled. [reconnectOnStall] optionally
 * reopens after 15 seconds without decoder progress, independently of that status.
 */
@Composable
fun CameraView(
    device: Device,
    cameraId: String,
    modifier: Modifier = Modifier,
    onResolution: (width: Int, height: Int) -> Unit = { _, _ -> },
    state: CameraViewState = rememberCameraViewState(),
    reconnectOnStall: Boolean = false,
    onFailure: (Failure) -> Unit,
) {
    val lifecycle = LocalLifecycleOwner.current.lifecycle
    val resize by rememberUpdatedState(onResolution)
    val report by rememberUpdatedState(onFailure)
    key(device, cameraId, state, reconnectOnStall) {
        var lease by remember { mutableStateOf<SurfaceLease?>(null) }
        AndroidView(
            factory = { context ->
                CameraPlayer(
                    context,
                    failed = { report(Failure.FAILED) },
                    resized = { width, height -> resize(width, height) },
                ).apply {
                    holder.addCallback(object : SurfaceHolder.Callback {
                        override fun surfaceCreated(holder: SurfaceHolder) {
                            lease = SurfaceLease(this@apply)
                        }
                        override fun surfaceDestroyed(holder: SurfaceHolder) {
                            if (lease?.player === this@apply) lease = null
                        }
                        override fun surfaceChanged(holder: SurfaceHolder, format: Int, width: Int, height: Int) {}
                    })
                }
            },
            modifier = modifier,
            onRelease = { it.close() },
        )
        val current = lease
        if (current != null) LaunchedEffect(current, lifecycle) {
            val player = current.player
            lifecycle.repeatOnLifecycle(Lifecycle.State.STARTED) {
                if (current !== lease) return@repeatOnLifecycle
                state.attach(current)
                try {
                    streamWithRecovery(
                        now = SystemClock::elapsedRealtime,
                        progress = { player.progressAtMillis },
                        open = { device.open(cameraId) },
                        start = player::startPlayback,
                        reconnectOnStall = reconnectOnStall,
                    ) { stream ->
                        state.observe(current, player.playback) {
                            while (currentCoroutineContext().isActive) player.append(stream.next())
                        }
                    }
                } catch (error: CameraException) {
                    if (current === lease && isActive) {
                        player.pausePlayback()
                        state.update(current, PlaybackState(PlaybackPhase.FAILED))
                        report(error.reason)
                        awaitCancellation()
                    }
                } finally {
                    state.detach(current)
                    if (current === lease) player.pausePlayback()
                }
            }
        }
    }
}

/** The watchdog must cancel a blocked read, and join it before opening a replacement. */
internal suspend fun <T : java.io.Closeable> streamWithRecovery(
    now: () -> Long,
    progress: () -> Long?,
    start: (recovering: Boolean) -> Unit,
    reconnectOnStall: Boolean = false,
    timeoutMillis: Long = 15_000L,
    open: suspend () -> T,
    read: suspend (T) -> Unit,
) {
    var recovering = false
    while (currentCoroutineContext().isActive) {
        // Discovery and subscription setup have their own transport timeout.
        val stalled = open().use { stream ->
            start(recovering)
            if (!reconnectOnStall) return read(stream)
            coroutineScope {
                val reader = launch { read(stream) }
                try {
                    while (reader.isActive) {
                        val last = progress() ?: return@coroutineScope false
                        val remaining = timeoutMillis - (now() - last)
                        if (remaining <= 0) return@coroutineScope true
                        // EOF ends both the observation and this deadline immediately.
                        if (withTimeoutOrNull(remaining) { reader.join() } != null) break
                    }
                    false
                } finally {
                    reader.cancel()
                }
            }
        }
        if (!stalled) return
        recovering = true
    }
}
