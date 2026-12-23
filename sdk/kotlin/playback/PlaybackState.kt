package dev.wendy.camera

import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow

/**
 * A player is IDLE without a surface, OPENING on first use and RECOVERING on a retry.
 * PLAYING needs a recent presentation. STALLED means three seconds have elapsed without
 * one, even if decoding continues. FAILED reports a decoder error. Only CLOSED is final.
 */
enum class PlaybackPhase { IDLE, OPENING, PLAYING, STALLED, RECOVERING, FAILED, CLOSED }

/**
 * [hasRecentOutput] includes frames submitted to the surface even if Android omitted
 * the presentation callback. A viewer can keep the picture visible during a stall while
 * hiding the live badge. The flow emits only when these values change.
 */
data class PlaybackState(
    val phase: PlaybackPhase = PlaybackPhase.IDLE,
    val hasRecentOutput: Boolean = false,
)

/** Main-thread state machine. Uses elapsed time for deadlines and nanoTime for MediaCodec. */
internal class PlaybackTracker {
    private val mutable = MutableStateFlow(PlaybackState())
    val state: StateFlow<PlaybackState> = mutable.asStateFlow()
    private var opened: Long? = null
    private var submitted: Long? = null
    private var presented: Long? = null
    private var lastRenderNanos = 0L
    private var starting = PlaybackPhase.OPENING

    val progress: Long? get() = submitted ?: opened

    fun start(now: Long, nowNanos: Long, recovering: Boolean = false) {
        if (mutable.value.phase == PlaybackPhase.CLOSED) return
        lastRenderNanos = nowNanos
        opened = now
        submitted = null
        presented = null
        starting = if (recovering) PlaybackPhase.RECOVERING else PlaybackPhase.OPENING
        mutable.value = PlaybackState(starting)
    }

    fun stop(closed: Boolean = false) {
        if (mutable.value.phase == PlaybackPhase.CLOSED) return
        opened = null
        submitted = null
        presented = null
        mutable.value = PlaybackState(if (closed) PlaybackPhase.CLOSED else PlaybackPhase.IDLE)
    }

    fun fail() {
        if (opened == null) return
        presented = null
        mutable.value = PlaybackState(PlaybackPhase.FAILED)
    }

    fun submit(at: Long, now: Long) {
        if (at < (opened ?: return)) return
        submitted = at
        if (mutable.value.phase == PlaybackPhase.FAILED) {
            starting = PlaybackPhase.RECOVERING
            opened = at
            mutable.value = PlaybackState(starting)
        }
        refresh(now)
    }

    fun render(nanos: Long, nowNanos: Long, now: Long) {
        if (opened == null || nanos <= lastRenderNanos || nanos > nowNanos) return
        lastRenderNanos = nanos
        val at = now - (nowNanos - nanos) / 1_000_000
        if (now - at >= FRESH_MILLIS) return
        presented = at
        mutable.value = PlaybackState(PlaybackPhase.PLAYING, true)
    }

    /** Next deadline, even if the network read never completes. */
    fun refresh(now: Long): Long? {
        val start = opened ?: return null
        if (mutable.value.phase == PlaybackPhase.FAILED) return null
        val deadline = (presented ?: start) + FRESH_MILLIS
        val outputDeadline = maxOf(submitted ?: start, presented ?: start) + FRESH_MILLIS
        val phase = when {
            now >= deadline -> PlaybackPhase.STALLED
            presented != null -> PlaybackPhase.PLAYING
            else -> starting
        }
        val output = (submitted != null || presented != null) && now < outputDeadline
        mutable.value = PlaybackState(phase, output)
        return when {
            deadline > now -> deadline - now
            outputDeadline > now -> outputDeadline - now
            else -> null
        }
    }

    private companion object { const val FRESH_MILLIS = 3_000L }
}
