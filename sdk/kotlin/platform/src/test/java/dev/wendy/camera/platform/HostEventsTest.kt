package dev.wendy.camera.platform

import kotlinx.coroutines.*
import kotlinx.coroutines.flow.toList
import org.json.JSONArray
import org.json.JSONObject
import org.junit.Assert.*
import org.junit.Test

class HostEventsTest {
    @Test fun oneReaderDeliversInOrderAndReleasesOnRetirement() = runBlocking {
        var reads = 0
        var released = false
        val transport = PreviewTransport { method, args ->
            if (method != "EventReaderCreate") assertEquals(17L, args.single())
            when (method) {
                "EventReaderCreate" -> 17L
                "EventReaderWait" -> reads++ == 0
                "EventReaderRead" -> JSONArray()
                    .put(JSONObject().put("Kind", 1).put("Text", "url"))
                    .put(JSONObject().put("Kind", 0x100000002L)) // unknown, never narrow to SignedIn
                    .put(JSONObject().put("Kind", 2).put("Text", "scope"))
                    .put(JSONObject().put("Kind", 11))
                    .put(JSONObject().put("Kind", 5).put("Session", 4).put("Stream", 8).put("Text", "lost"))
                "EventReaderCancel" -> { released = true }
                else -> error(method)
            }
        }
        assertEquals(listOf(HostEvent.OpenBrowser("url"), HostEvent.SignedIn("scope"), HostEvent.AccountChanged,
            HostEvent.LogFailed(4, 8, "lost")), transport.hostEvents().toList())
        assertTrue(released)
    }

    @Test fun cancellationWakesBlockedReaderWithoutDrainingEvents() = runBlocking {
        val waiting = CompletableDeferred<Unit>()
        val release = CompletableDeferred<Unit>()
        val transport = PreviewTransport { method, _ ->
            when (method) {
                "EventReaderCreate" -> 1L
                "EventReaderWait" -> withContext(NonCancellable) {
                    waiting.complete(Unit)
                    release.await()
                    true
                }
                "EventReaderCancel" -> release.complete(Unit)
                else -> error(method)
            }
        }
        withTimeout(3_000) {
            val reader = launch { transport.hostEvents().toList() }
            waiting.await()
            reader.cancelAndJoin()
            assertTrue(release.isCompleted)
        }
        Unit
    }

    @Test fun malformedReaderResultsFailAndReleaseOwnership() = runBlocking {
        val invalidReplies = listOf(
            "EventReaderWait" to "false",
            "EventReaderRead" to JSONObject(),
            "EventReaderRead" to JSONArray().put(JSONObject().put("Kind", 2.5)),
            "EventReaderRead" to JSONArray().put(JSONObject().put("Kind", 5).put("Session", 1.5).put("Stream", 2)),
        )
        for ((operation, reply) in invalidReplies) {
            var released = false
            var waits = 0
            val transport = PreviewTransport { method, _ ->
                when (method) {
                    operation -> reply
                    "EventReaderCreate" -> 10
                    "EventReaderWait" -> waits++ == 0
                    "EventReaderCancel" -> { released = true }
                    else -> error(method)
                }
            }
            val result = runCatching { transport.hostEvents().toList() }
            assertTrue(result.exceptionOrNull() is IllegalArgumentException)
            assertTrue(released)
        }
    }
}
