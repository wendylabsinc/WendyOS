package dev.wendy.camera

import java.io.Closeable
import kotlinx.coroutines.*
import kotlinx.coroutines.test.runTest
import org.junit.Assert.*
import org.junit.Test

class PlaybackTest {
    private val openStream = { Closeable {} }

    @OptIn(ExperimentalCoroutinesApi::class)
    @Test fun watchdogStartsOnlyAfterSlowOpenAndDoesNotSwallowSetupTimeout() = runTest {
        var attempts = 0
        var started = 0L
        val events = mutableListOf<String>()
        val error = runCatching {
            streamWithRecovery(
                now = { testScheduler.currentTime },
                progress = { started },
                start = { started = testScheduler.currentTime; events += "start $started" },
                reconnectOnStall = true,
                open = {
                    if (++attempts == 1) {
                        delay(16_000)
                        Closeable { events += "close ${testScheduler.currentTime}" }
                    } else {
                        delay(20_000)
                        throw CameraException(Failure.DISCONNECTED)
                    }
                },
            ) { awaitCancellation() }
        }.exceptionOrNull()
        assertEquals(Failure.DISCONNECTED, (error as CameraException).reason)
        assertEquals(listOf("start 16000", "close 31000"), events)
        assertEquals(2, attempts)
    }

    @Test fun lifecycleCancellationInterruptsSetupBeforeStartingDecoder() = runTest {
        val opened = CompletableDeferred<Unit>()
        var cancelled = false
        val job = launch {
            streamWithRecovery<Closeable>(
                now = { error("Unexpected watchdog") },
                progress = { error("Unexpected progress") },
                start = { error("Unexpected decoder") },
                reconnectOnStall = true,
                open = {
                    opened.complete(Unit)
                    try { awaitCancellation() } finally { cancelled = true }
                },
            ) { error("Unexpected read") }
        }
        opened.await()
        job.cancelAndJoin()
        assertTrue(cancelled)
    }

    @Test fun packetsDoNotProvePresentationAndOutputCannotRenewAStaleBadge() {
        val tracker = PlaybackTracker()
        val state = tracker.state
        tracker.start(0, 0)
        assertEquals(PlaybackState(PlaybackPhase.OPENING), state.value)
        tracker.submit(10, 10)
        assertEquals(PlaybackState(PlaybackPhase.OPENING, true), state.value)
        tracker.render(20_000_000, 25_000_000, 25)
        assertEquals(PlaybackState(PlaybackPhase.PLAYING, true), state.value)
        tracker.submit(3000, 3000)
        assertEquals(20L, tracker.refresh(3000))
        assertEquals(2980L, tracker.refresh(3020))
        assertEquals(PlaybackState(PlaybackPhase.STALLED, true), state.value)
        assertNull(tracker.refresh(6000))
        assertEquals(PlaybackState(PlaybackPhase.STALLED), state.value)
        // Delayed presentation from before the stall cannot manufacture a fresh frame.
        tracker.render(30_000_000, 6_000_000_000, 6000)
        assertEquals(PlaybackPhase.STALLED, state.value.phase)
        tracker.render(6_000_000_000, 6_000_000_000, 6000)
        assertEquals(PlaybackPhase.PLAYING, state.value.phase)
    }

    @Test fun delayedFramesCannotResurrectPreviousSurfacesOrReleasedPlayers() {
        val tracker = PlaybackTracker()
        tracker.start(10, 100)
        tracker.render(110, 111, 12)
        tracker.stop()
        assertNull(tracker.progress)
        tracker.render(120, 121, 20)
        assertEquals(PlaybackPhase.IDLE, tracker.state.value.phase)
        tracker.start(20, 200)
        tracker.render(190, 201, 21)
        tracker.submit(19, 21)
        assertEquals(PlaybackState(PlaybackPhase.OPENING), tracker.state.value)
        tracker.refresh(3020)
        assertEquals(PlaybackPhase.STALLED, tracker.state.value.phase)
        tracker.fail()
        assertEquals(PlaybackPhase.FAILED, tracker.state.value.phase)
        tracker.submit(3025, 3025)
        assertEquals(PlaybackPhase.RECOVERING, tracker.state.value.phase)
        tracker.stop(closed = true)
        tracker.start(3030, 220)
        tracker.stop()
        assertEquals(PlaybackPhase.CLOSED, tracker.state.value.phase)
    }

    @Test fun replacingAViewDetachesTheOldObserver() {
        val state = CameraViewState()
        val first = Any()
        val second = Any()
        state.attach(first)
        state.update(first, PlaybackState(PlaybackPhase.PLAYING, true))
        state.attach(second)
        state.update(second, PlaybackState(PlaybackPhase.OPENING))
        state.update(first, PlaybackState(PlaybackPhase.FAILED))
        state.detach(first)
        assertEquals(PlaybackPhase.OPENING, state.playback.value.phase)
        state.detach(second)
        assertEquals(PlaybackPhase.IDLE, state.playback.value.phase)
    }

    @Test fun eofStopsObservationImmediatelyWithOrWithoutReconnect() = runBlocking {
        for (retry in listOf(false, true)) {
            val source = kotlinx.coroutines.flow.MutableStateFlow(PlaybackState(PlaybackPhase.OPENING))
            val view = CameraViewState()
            val owner = Any()
            view.attach(owner)
            withTimeout(1000) {
                streamWithRecovery({ 0 }, { 0 }, { assertFalse(it) }, reconnectOnStall = retry, open = openStream) {
                    view.observe(owner, source) {
                        assertEquals(1, source.subscriptionCount.value)
                    }
                }
            }
            assertEquals(0, source.subscriptionCount.value)
        }
    }

    @Test fun recoveryNeverRetriesAccountOrTransportFailures() = runBlocking {
        for (failure in listOf(Failure.SIGN_IN, Failure.DISCONNECTED)) {
            var attempts = 0
            val error = runCatching {
                streamWithRecovery({ 0 }, { 0 }, { attempts++ }, reconnectOnStall = true, open = openStream) {
                    throw CameraException(failure)
                }
            }.exceptionOrNull()
            assertEquals(failure, (error as CameraException).reason)
            assertEquals(1, attempts)
        }
    }

    @Test fun noReconnectWatchdogByDefault() = runBlocking {
        var reads = 0
        streamWithRecovery({ error("Unexpected clock read") }, { null }, { assertFalse(it) }, open = openStream) { reads++ }
        assertEquals(1, reads)
    }

    @Test fun aBlockedReadIsClosedBeforeRecoveryAndLifecycleCancellationClosesItsReplacement() = runBlocking {
        val events = mutableListOf<String>()
        val restarted = CompletableDeferred<Unit>()
        var attempt = 0
        var clock = 0L
        val job = launch {
            streamWithRecovery(
                now = { clock },
                progress = { if (attempt == 1) 0L else 100L },
                start = { attempt++; events += if (it) "recover" else "open" },
                reconnectOnStall = true,
                timeoutMillis = 10,
                open = openStream,
            ) {
                clock = 100L
                if (attempt == 2) restarted.complete(Unit)
                try { awaitCancellation() } finally { events += "close" }
            }
        }
        withTimeout(2000) { restarted.await() }
        job.cancelAndJoin()
        assertEquals(listOf("open", "close", "recover", "close"), events)
    }
}
