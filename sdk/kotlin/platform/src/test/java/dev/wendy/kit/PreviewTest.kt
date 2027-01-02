package dev.wendy.kit

import kotlinx.coroutines.*
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.flow.toList
import org.json.JSONArray
import org.json.JSONObject
import org.junit.Assert.*
import org.junit.Test

class PreviewTest {
    @Test fun thermalReadTrustsOnlyLocalSetupAndPreservesLegacyPayload() = runBlocking {
        val frames = JSONObject().put("SetupMillis", 999999)
        val transport = PreviewTransport { method, _ ->
            when (method) {
                "PreviewCreate" -> 1L
                "ThermalFrames" -> frames
                "ThermalRead" -> JSONObject().put("Frames", frames).put("SetupMillis", 3000)
                else -> null
            }
        }
        transport.withPreview("device", true) {
            assertSame(frames, thermalFrames())
            val read = thermalRead()
            assertSame(frames, read.frames)
            assertEquals(13000L, read.requestStart(10000L, 14500L))
            assertThrows(IllegalArgumentException::class.java) { read.requestStart(10000L, 11000L) }
            Unit
        }
    }

    @Test fun cameraAndFrameTypesRoundTripInOrder() = runBlocking {
        val calls = mutableListOf<String>()
        val transport = PreviewTransport { method, args ->
            calls += method
            when (method) {
                "PreviewCreate" -> 42L
                "PreviewCameras" -> {
                    assertArrayEquals(arrayOf<Any?>(42L, "cloud://asset", true), args)
                    JSONArray().put(JSONObject().put("stable_id", "usb").put("name", "Live"))
                }
                "PreviewPlay" -> assertArrayEquals(arrayOf<Any?>(42L, "usb"), args)
                "PreviewWait" -> JSONArray()
                    .put(JSONObject().put("Kind", 6).put("Bytes", "AAAB"))
                    .put(JSONObject().put("Kind", 8).put("Bytes", "AQI="))
                    .put(JSONObject().put("Kind", 9).put("Thermal", JSONObject()
                        .put("Width", 1).put("Height", 1).put("RGBA", "AQIDBA==")))
                else -> assertArrayEquals(arrayOf<Any?>(42L), args)
            }
        }
        transport.withPreview("cloud://asset", true) {
            val camera = cameras().single()
            assertEquals(PreviewCamera("usb", "Live", false, null), camera)
            val batch = frames(camera.id).first()
            assertArrayEquals(byteArrayOf(0, 0, 1), (batch[0] as PreviewFrame.Video).bytes)
            assertArrayEquals(byteArrayOf(1, 2), (batch[1] as PreviewFrame.Image).bytes)
            assertArrayEquals(byteArrayOf(1, 2, 3, 4), (batch[2] as PreviewFrame.Thermal).rgba)
        }
        assertEquals(listOf("PreviewCancel", "PreviewClose"), calls.takeLast(2))
    }

    @Test fun cancellationInterruptsBlockedNativeReadBeforeClosing() = runBlocking {
        val reading = CompletableDeferred<Unit>()
        val interrupted = CompletableDeferred<Unit>()
        val calls = mutableListOf<String>()
        val transport = PreviewTransport { method, _ ->
            calls += method
            when (method) {
                "PreviewCreate" -> 1L
                "PreviewWait" -> withContext(NonCancellable) {
                    reading.complete(Unit)
                    interrupted.await()
                    JSONArray()
                }
                "PreviewCancel" -> interrupted.complete(Unit)
                else -> null
            }
        }
        withTimeout(3000) {
            val job = launch { transport.withPreview("device", false) { frames("usb").first() } }
            reading.await()
            job.cancelAndJoin()
        }
        assertEquals(listOf("PreviewCreate", "PreviewPlay", "PreviewWait", "PreviewCancel", "PreviewClose"), calls)
    }

    @Test fun escapedFlowCannotStartAfterItsOwnerCloses() = runBlocking {
        val calls = mutableListOf<String>()
        val transport = PreviewTransport { method, _ -> calls += method; 1L }
        val escaped = transport.withPreview("asset", false) { frames("sensor") }
        val failure = runCatching { escaped.first() }.exceptionOrNull()
        assertTrue(failure is IllegalStateException)
        assertEquals(listOf("PreviewCreate", "PreviewCancel", "PreviewClose"), calls)
    }

    @Test fun malformedThermalPixelsReleaseThePreview() = runBlocking {
        val calls = mutableListOf<String>()
        val transport = PreviewTransport { method, _ ->
            calls += method
            when (method) {
                "PreviewCreate" -> 7L
                "PreviewWait" -> JSONArray().put(JSONObject().put("Kind", 9).put("Thermal",
                    JSONObject().put("Width", 100).put("Height", 100).put("RGBA", "AQIDBA==")))
                else -> null
            }
        }
        val failure = runCatching {
            transport.withPreview("asset", false) { frames("sensor").first() }
        }.exceptionOrNull()
        assertTrue(failure is IllegalArgumentException)
        assertEquals(listOf("PreviewCancel", "PreviewClose"), calls.takeLast(2))
    }

    @Test fun cancellingOnlyCollectorWakesNativeRead() = runBlocking {
        val reading = CompletableDeferred<Unit>()
        val interrupted = CompletableDeferred<Unit>()
        val calls = mutableListOf<String>()
        val transport = PreviewTransport { method, _ ->
            calls += method
            when (method) {
                "PreviewCreate" -> 1L
                "PreviewWait" -> withContext(NonCancellable) {
                    reading.complete(Unit)
                    interrupted.await()
                    JSONArray()
                }
                "PreviewCancel" -> interrupted.complete(Unit)
                else -> null
            }
        }
        withTimeout(3000) {
            transport.withPreview("device", false) {
                val collection = launch { frames("usb").first() }
                reading.await()
                collection.cancelAndJoin()
                ensureActive()
                assertTrue(interrupted.isCompleted)
            }
        }
        assertEquals(listOf("PreviewCreate", "PreviewPlay", "PreviewWait", "PreviewCancel", "PreviewClose"), calls)
    }

    @Test fun terminalBatchFinishesOnceAndSkipsUnrelatedEvents() = runBlocking {
        var reads = 0
        val transport = PreviewTransport { method, _ ->
            when (method) {
                "PreviewCreate" -> 3L
                "PreviewWait" -> when (++reads) {
                    1 -> JSONArray().put(JSONObject().put("Kind", 4))
                    2 -> JSONArray().put(JSONObject().put("Kind", 6).put("Bytes", "AQI="))
                    3 -> JSONArray()
                    else -> error("Read after retirement")
                }
                else -> null
            }
        }
        transport.withPreview("device", false) {
            val batch = frames("usb").toList().single()
            assertArrayEquals(byteArrayOf(1, 2), (batch.single() as PreviewFrame.Video).bytes)
            assertTrue(runCatching { frames("usb").first() }.exceptionOrNull() is IllegalStateException)
        }
        assertEquals(3, reads)
    }

    @Test fun malformedBatchDoesNotSilentlyLoseAnOrderedChunk() = runBlocking {
        for (invalid in listOf(JSONObject(), JSONArray().put(42))) {
            val transport = PreviewTransport { method, _ ->
                when (method) {
                    "PreviewCreate" -> 1L
                    "PreviewWait" -> invalid
                    else -> null
                }
            }
            val error = runCatching {
                transport.withPreview("device", false) { frames("usb").first() }
            }.exceptionOrNull()
            assertTrue(error is IllegalArgumentException)
        }
    }

    @Test fun malformedHandleCannotStartOrCancelAnotherPreview() = runBlocking {
        val calls = mutableListOf<String>()
        val transport = PreviewTransport { method, _ -> calls += method; 1.5 }
        val result = runCatching { transport.withPreview("device", false) {} }
        assertTrue(result.exceptionOrNull() is IllegalArgumentException)
        assertEquals(listOf("PreviewCreate"), calls)
    }

    @Test fun thermalDimensionsMustBeIntegersBeforeNarrowing() = runBlocking {
        for (width in listOf(1.5, 0x100000001L, "1")) {
            val frame = JSONObject().put("Width", width).put("Height", 1).put("RGBA", "AQIDBA==")
            val transport = PreviewTransport { method, _ ->
                when (method) {
                    "PreviewCreate" -> 1L
                    "PreviewWait" -> JSONArray().put(JSONObject().put("Kind", 9).put("Thermal", frame))
                    else -> null
                }
            }
            val result = runCatching { transport.withPreview("device", false) { frames("usb").first() } }
            assertTrue(result.exceptionOrNull() is IllegalArgumentException)
        }
    }
}
