package dev.wendy.camera.platform

import java.io.File
import java.nio.file.Files
import java.time.Instant
import kotlinx.coroutines.*
import org.json.JSONArray
import org.json.JSONObject
import org.junit.Assert.*
import org.junit.Rule
import org.junit.Test
import org.junit.rules.TemporaryFolder

class HostMediaTest {
    @get:Rule val cache = TemporaryFolder()

    private fun media(transport: PreviewTransport) = HostMedia(transport, cache.root)

    private suspend fun rejects(block: suspend () -> Unit) {
        val error = runCatching { block() }.exceptionOrNull()
        assertTrue("Expected malformed data to fail, got $error", error is IllegalArgumentException)
    }

    @Test fun inboxPreservesLegacyAndRecordingIdentitiesAndSubsecondTime() = runBlocking {
        val inbox = media { method, arguments ->
            assertEquals("Inbox", method)
            assertEquals("account", arguments.single())
            JSONArray("""[
                {"organization_id":"org","created_at":{"seconds":123,"nanos":500000000},
                 "title":"Event","body":"Motion","notification_id":"event","deep_link":"wendy://device",
                 "metadata":{"recording_campaign":"doors","recording_event_id":"event"}},
                {"organization_id":"org","created_at":{"seconds":100}}
            ]""")
        }.inbox("account")
        assertEquals(Instant.ofEpochMilli(123500), inbox.first().createdAt)
        assertEquals("doors", inbox.first().recordingCampaign)
        assertEquals("event", inbox.first().recordingEventId)
        assertEquals("wendy://device", inbox.first().deepLink)
        assertNull(inbox.last().id)
        assertNull(inbox.last().recordingEventId)
    }

    @Test fun malformedInboxCannotSupplyAnActionOrFabricateAnEmptyInbox() = runBlocking {
        val good = JSONObject("""{"organization_id":"org","created_at":{"seconds":1}}""")
        for (invalid in listOf(null, JSONObject(), JSONArray().put("bad"),
            JSONArray().put(good).put(JSONObject()),
            JSONArray().put(JSONObject(good.toString()).put("metadata", "not-an-object")),
            JSONArray().put(JSONObject(good.toString()).put("notification_id", 42)),
            JSONArray().put(JSONObject(good.toString()).put("created_at", JSONObject().put("nanos", -1))),
            JSONArray().put(JSONObject(good.toString()).put("created_at", JSONObject().put("seconds", 1.25))),
        )) rejects { media { _, _ -> invalid }.inbox("account") }
    }

    private fun evidence() = JSONObject("""{
        "maximumCelsius":51.25,"notificationIDs":["event"],"campaign":"doors",
        "types":["Thermal","Event"],"labels":["door"],"complete":false,
        "contentKinds":["Video"],"hasVisualMedia":true
    }""")

    @Test fun galleryChoosesTheRequestedDetailAndPreservesIncompleteEvidence() = runBlocking {
        val calls = mutableListOf<String>()
        val host = media { method, arguments ->
            assertArrayEquals(arrayOf("cloud://asset", "episode"), arguments)
            calls += method
            evidence()
        }
        val result = host.gallery("cloud://asset", "episode")
        assertFalse(result.complete)
        assertEquals(51.25, result.maximumCelsius!!, 0.0)
        assertEquals(listOf("event"), result.notificationIds)
        assertEquals("doors", result.campaign)
        assertTrue(host.gallery("cloud://asset", "episode", mediaOnly = true).mediaOnly)
        assertEquals(listOf("GalleryMetadata", "GalleryMedia"), calls)
    }

    @Test fun malformedGalleryValuesDoNotBecomeLabelOrEventMatches() = runBlocking {
        for (invalid in listOf(null, JSONObject(), JSONArray(),
            evidence().put("types", "Thermal"), evidence().put("labels", JSONArray().put(1)),
            evidence().put("notificationIDs", JSONArray().put(JSONObject.NULL)),
            evidence().put("complete", "false"), evidence().put("maximumCelsius", "51"),
        )) rejects { media { _, _ -> invalid }.gallery("asset", "episode") }
    }

    private fun recording() = JSONObject("""{
        "Start":0,"End":4000000000,
        "Tracks":[{"ID":"lidar","Kind":"lidar"},{"ID":"temp","Name":"Temperature","Kind":"numeric"}],
        "Samples":[{"Track":"temp","Time":2000000000,"Value":21.5,"HasValue":true,"Unit":"C","Image":null},
                   {"Track":"temp","Time":1000000000,"Value":20,"HasValue":true,"Points":null},
                   {"Track":"lidar","Time":500000000,"Image":"AQI=","HasValue":false,"Points":[{"X":1,"Y":2,"Z":3}]}],
        "Videos":null,"Audio":null,"Warnings":["clipped"]
    }""")

    private fun JSONObject.video(file: File, vararg times: Long): JSONObject =
        put("Videos", JSONArray().put(JSONObject().put("Track", "camera").put("Path", file.absolutePath)
            .put("Times", JSONArray(times.toList()))))

    @Test fun scopedPlaybackPreservesRouteAndReadsNativePointAndMediaFormats() = runBlocking {
        val clip = cache.newFile("clip.mp4")
        val sound = cache.newFile("audio.wav")
        val calls = mutableListOf<String>()
        val host = media { method, args ->
            calls += method
            when (method) {
                "BeginRecordingRead" -> 25L
                "PlayRecording" -> {
                    assertArrayEquals(arrayOf<Any?>(25L, "device", true, "episode"), args)
                    recording().video(clip, 0, 1_500_000_000)
                        .put("Audio", JSONArray().put(JSONObject().put("Track", "mic").put("Path", sound.absolutePath)
                            .put("Start", 0).put("End", 3_000_000_000)))
                }
                "EndRecordingRead" -> assertEquals(25L, args.single())
                else -> error(method)
            }
        }
        val playback = host.playback("device", "episode", true)
        assertEquals(listOf("BeginRecordingRead", "PlayRecording", "EndRecordingRead"), calls)
        assertEquals(listOf(0.5, 1.0, 2.0), playback.samples.map { it.seconds })
        assertEquals(listOf(null, 20.0, 21.5), playback.samples.map { it.value })
        assertArrayEquals(floatArrayOf(1f, 2f, 3f), playback.samples.first().points, 0f)
        assertArrayEquals(byteArrayOf(1, 2), playback.samples.first().image)
        assertArrayEquals(doubleArrayOf(0.0, 1.5), playback.videos.single().times, 0.0)
        assertEquals(3.0, playback.audio.single().end, 0.0)
        assertEquals(listOf("clipped"), playback.warnings)
        assertTrue(clip.exists() && sound.exists())
    }

    @Test fun connectedPlaybackKeepsTheExistingSessionAndRejectsAnInvalidSelection() = runBlocking {
        val host = media { method, args ->
            assertEquals("VisualEpisode", method)
            assertArrayEquals(arrayOf<Any?>(7L, "episode"), args)
            recording()
        }
        assertEquals(4.0, host.connectedPlayback(7, "episode").end, 0.0)
        rejects { host.connectedPlayback(0, "episode") }
    }

    @Test fun pausedOrMalformedHandlesNeverOpenMedia() = runBlocking {
        for (response in listOf(null, 0L, -1L, "7", 1.5)) {
            val host = media { method, _ ->
                assertEquals("BeginRecordingRead", method)
                response
            }
            val error = runCatching { host.playback("device", "episode", false) }.exceptionOrNull()
            assertTrue(error is IllegalArgumentException || error is IllegalStateException)
        }
    }

    @Test fun invalidRecordingShapesAndPathsReleaseTheRead() = runBlocking {
        val clip = cache.newFile("clip.mp4")
        val link = File(cache.root, "link")
        Files.createSymbolicLink(link.toPath(), clip.toPath())
        val nested = File(cache.newFolder(), "outside.mp4").apply { createNewFile() }
        val invalid = listOf(null, JSONObject(), recording().put("Start", "0"),
            recording().put("End", 0), recording().put("Samples", false),
            recording().put("Tracks", JSONArray().put(JSONObject.NULL)),
            recording().video(clip, 4, 1), recording().video(clip),
            recording().video(link, 0), recording().video(nested, 0),
            recording().apply { getJSONArray("Samples").getJSONObject(0).put("Value", "hot") },
            recording().apply { getJSONArray("Samples").getJSONObject(2).put("Image", "???") },
            recording().apply { getJSONArray("Samples").getJSONObject(2).put("Points", JSONArray().put(JSONObject())) },
        )
        for (response in invalid) {
            var ended = 0
            val host = media { method, _ ->
                when (method) {
                    "BeginRecordingRead" -> 3
                    "PlayRecording" -> response
                    "EndRecordingRead" -> ended++
                    else -> error(method)
                }
            }
            rejects { host.playback("device", "episode", false) }
            assertEquals(1, ended)
        }
        assertTrue(clip.exists() && nested.exists())
    }

    @Test fun cancellationDuringAcquisitionOrBlockedPlaybackRetiresExactlyOneHandle() = runBlocking {
        for (duringOpen in listOf(true, false)) {
            val blocked = CompletableDeferred<Unit>()
            val resume = CompletableDeferred<Unit>()
            val calls = mutableListOf<String>()
            val host = media { method, _ ->
                calls += method
                when (method) {
                    "BeginRecordingRead" -> {
                        if (duringOpen) { blocked.complete(Unit); resume.await() }
                        77L
                    }
                    "PlayRecording" -> withContext(NonCancellable) {
                        blocked.complete(Unit)
                        withTimeout(2000) { resume.await() }
                        recording()
                    }
                    "EndRecordingRead" -> resume.complete(Unit)
                    else -> error(method)
                }
            }
            withTimeout(3000) {
                val job = launch { host.playback("device", "episode", false) }
                blocked.await()
                job.cancel()
                if (duringOpen) resume.complete(Unit)
                job.join()
            }
            assertEquals(1, calls.count { it == "EndRecordingRead" })
            assertEquals(!duringOpen, "PlayRecording" in calls)
        }
    }
}
