package dev.wendy.camera.platform

import kotlinx.coroutines.*
import org.json.JSONObject
import org.junit.Assert.*
import org.junit.Test

class OSUpdateTest {
    @Test fun leavingAndReopeningNeverStartsAnotherInstall(): Unit = runBlocking {
        val starts = mutableListOf<Boolean>()
        var id = "first"
        val host = PreviewTransport { method, args ->
            assertEquals("MobileOSUpdate", method)
            assertEquals(5L, args[0])
            starts.add(args[2] as Boolean)
            JSONObject().put("status", JSONObject()).put("install", JSONObject()
                .put("id", id).put("active", true).put("percent", 77))
        }
        val updates = OSUpdates(host, 5L)
        val initial = updates.install("https://example.invalid/image")
        assertEquals("first", initial.progress.operationId)
        val monitor = launch(start = CoroutineStart.UNDISPATCHED) { updates.follow("first") }
        monitor.cancelAndJoin()
        val reopened = OSUpdates(host, 5L)
        assertEquals(initial.progress, reopened.refresh().progress)
        assertEquals(0.77f, reopened.state.value?.progress?.fraction)
        id = "second"
        reopened.refresh()
        withTimeout(500) { reopened.follow("first") }
        assertEquals(listOf(true, false, false), starts)
    }

    @Test fun invalidReplyDoesNotPublishSuccess(): Unit = runBlocking {
        val updates = OSUpdates(PreviewTransport { _, _ -> JSONObject() }, 8L)
        assertTrue(runCatching { updates.refresh() }.isFailure)
        assertNull(updates.state.value)
    }
}
