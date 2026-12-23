package dev.wendy.android

import dev.wendy.camera.platform.RecordingAudio
import dev.wendy.camera.platform.RecordingPlayback
import dev.wendy.camera.platform.RecordingSample
import dev.wendy.camera.platform.RecordingTrack
import dev.wendy.camera.platform.RecordingVideo
import org.junit.Assert.*
import org.junit.Test

class RecordingTest {
    private val bounds = TimelineViewport.fitted(0.0, 10.0)

    @Test fun zoomKeepsTheAnchorTimeFixedAndStaysInBounds() {
        val zoomed = bounds.zoomed(2.0, 0.25, bounds)
        assertEquals(5.0, zoomed.span, 1e-9)
        assertEquals(2.5, zoomed.time(0.25), 1e-9)
        assertEquals(bounds, bounds.zoomed(0.5, 0.5, bounds))
        // Zoom never goes below one millisecond.
        assertEquals(0.001, bounds.zoomed(1e9, 0.5, bounds).span, 1e-9)
        assertEquals(bounds, bounds.zoomed(Double.NaN, 0.5, bounds))
    }

    @Test fun panAndRevealClampToTheEpisode() {
        val window = TimelineViewport(2.0, 4.0)
        assertEquals(TimelineViewport(8.0, 10.0), window.panned(100.0, bounds))
        assertEquals(TimelineViewport(0.0, 2.0), window.panned(-100.0, bounds))
        assertEquals(window, window.revealing(3.0, bounds))
        val revealed = window.revealing(9.0, bounds)
        assertTrue(9.0 in revealed.start..revealed.end)
        assertEquals(2.0, revealed.span, 1e-9)
    }

    @Test fun upperBoundFindsLatestSample() {
        val times = doubleArrayOf(0.0, 1.0, 1.0, 2.5)
        assertEquals(0, upperBound(times, -1.0))
        assertEquals(3, upperBound(times, 1.0))
        assertEquals(4, upperBound(times, 9.0))
    }

    @Test fun snapshotReadsTracksSamplesMediaAndPoints() {
        val snapshot = RecordingSnapshot(RecordingPlayback(
            start = 0.0, end = 4.0,
            tracks = listOf(RecordingTrack("lidar", "Lidar", "lidar"), RecordingTrack("temp", "Temperature", "numeric")),
            samples = listOf(
                RecordingSample("lidar", 0.5, points = floatArrayOf(1f, 2f, 3f, -1f, 0f, 0.5f)),
                RecordingSample("temp", 1.0, value = 20.0),
                RecordingSample("temp", 2.0, unit = "C", value = 21.5),
            ),
            videos = listOf(RecordingVideo("cam", "/tmp/a.mp4", doubleArrayOf(1.0, 2.0))),
            audio = listOf(RecordingAudio("mic", "/tmp/a.wav", 0.0, 3.0)),
            warnings = listOf("clipped"),
        ))
        assertEquals(4.0, snapshot.end, 0.0)
        assertEquals(listOf(20.0, 21.5), snapshot.numeric("temp").map { it.value })
        assertEquals(20.0, snapshot.latest("temp", 1.5)!!.value!!, 0.0)
        assertNull(snapshot.latest("temp", 0.5))
        assertArrayEquals(floatArrayOf(1f, 2f, 3f, -1f, 0f, 0.5f), snapshot.latest("lidar", 1.0)!!.points, 0f)
        assertEquals(1.0, snapshot.videos.single().frame(1.5)!!, 0.0)
        assertNull(snapshot.videos.single().frame(0.5))
        assertEquals(3.0, snapshot.audio.single().end, 0.0)
        assertEquals(listOf("/tmp/a.mp4", "/tmp/a.wav"), snapshot.mediaPaths)
        assertEquals("clipped", snapshot.warnings)
    }

    @Test fun audioFollowsTheSegmentAtTheCursor() {
        val snapshot = RecordingSnapshot(RecordingPlayback(
            start = 0.0, end = 30.0,
            audio = listOf(
                RecordingAudio("mic", "/tmp/a.wav", 0.0, 10.0),
                RecordingAudio("mic", "/tmp/b.wav", 10.0, 20.0),
                RecordingAudio("other", "/tmp/c.wav", 0.0, 30.0),
            ),
        ))
        assertEquals("/tmp/a.wav", snapshot.audioAt("mic", 9.9)!!.path)
        assertEquals("/tmp/b.wav", snapshot.audioAt("mic", 10.0)!!.path)
        assertEquals("/tmp/b.wav", snapshot.audioAt("mic", 15.0)!!.path)
        // Outside every segment the nearest one stays selected, so the page still says there is no audio here.
        assertEquals("/tmp/b.wav", snapshot.audioAt("mic", 25.0)!!.path)
        assertEquals("/tmp/a.wav", snapshot.audioAt("mic", -1.0)!!.path)
        assertNull(snapshot.audioAt("lidar", 5.0))
    }
}
