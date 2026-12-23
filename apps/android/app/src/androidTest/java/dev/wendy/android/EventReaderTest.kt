package dev.wendy.android

import androidx.test.core.app.ApplicationProvider
import androidx.test.ext.junit.runners.AndroidJUnit4
import dev.wendy.camera.platform.PreviewTransport
import dev.wendy.camera.platform.hostEvents
import kotlinx.coroutines.*
import kotlinx.coroutines.flow.collect
import org.json.JSONArray
import org.junit.Assert.*
import org.junit.Test
import org.junit.runner.RunWith

@RunWith(AndroidJUnit4::class)
class EventReaderTest {
    @Test fun hostCanCancelAndReopenAcrossJni(): Unit = runBlocking {
        val backend = ApplicationProvider.getApplicationContext<WendyApplication>().backend
        backend.initialize()
        withTimeout(10_000) {
            repeat(3) {
                val waiting = CompletableDeferred<Unit>()
                val transport = PreviewTransport { method, args ->
                    if (method == "EventReaderWait") waiting.complete(Unit)
                    backend.call(method, *args)
                }
                val reader = launch { transport.hostEvents().collect() }
                waiting.await()
                assertEquals(0L, (backend.call("EventReaderCreate") as Number).toLong())
                reader.cancelAndJoin()
            }
        }
    }

    @Test fun previewWaitsRetireIndependentlyAcrossJni(): Unit = runBlocking {
        val backend = ApplicationProvider.getApplicationContext<WendyApplication>().backend
        backend.initialize()
        backend.call("SetMobileState", true, "", "")
        try {
            withTimeout(10_000) {
                val ids = List(2) { (backend.call("PreviewCreate") as Number).toLong() }
                assertTrue(ids.all { it > 0 } && ids.distinct().size == 2)
                try {
                    val waits = ids.map { id ->
                        async(start = CoroutineStart.UNDISPATCHED) { backend.call("PreviewWait", id) as JSONArray }
                    }
                    backend.call("PreviewCancel", ids[0])
                    assertEquals(0, waits[0].await().length())
                    assertFalse(waits[1].isCompleted)
                    backend.call("SetMobileState", false, "", "")
                    assertEquals(0, waits[1].await().length())
                } finally {
                    withContext(NonCancellable) { ids.forEach { backend.call("PreviewClose", it) } }
                }
            }
        } finally {
            backend.call("SetMobileState", false, "", "")
        }
    }
}
