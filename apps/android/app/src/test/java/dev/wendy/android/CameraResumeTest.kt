package dev.wendy.android

import dev.wendy.kit.*
import dev.wendy.ui.*
import dev.wendy.sites.*
import dev.wendy.vpn.*
import dev.wendy.kit.DiscoveredDevice as Device

import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.runBlocking
import org.junit.Assert.*
import org.junit.Test

class CameraResumeTest {
    private fun camera(index: Int, stableID: String) = json("id" to index, "stable_id" to stableID)

    @Test fun fullscreenUsesNewDescriptorAfterReindexing() {
        val original = camera(0, "front")
        val selection = FullscreenCamera(7, original)
        val replacement = camera(0, "rear")
        val current = camera(1, "front")
        assertSame(original, selection.resolve(7, listOf(original)))
        assertNull(selection.resolve(0, listOf(original)))
        assertNull(selection.resolve(9, emptyList()))
        assertNull(selection.resolve(9, listOf(replacement)))
        assertSame(current, selection.resolve(9, listOf(replacement, current)))
        assertNull(selection.resolve(9, listOf(current, camera(2, "front"))))
    }

    @Test fun numericOnlyCameraIsScopedToOneSession() {
        val camera = camera(0, "")
        val selection = FullscreenCamera(7, camera)
        assertSame(camera, selection.resolve(7, listOf(camera)))
        assertNull(selection.resolve(9, listOf(camera)))
    }

    @Test fun disposalSkipsRetiredCameraAndHandlesConcurrentDisconnect() = runBlocking {
        var active = 0L
        stopCameraIfCurrent(7, { active }) { fail("Disconnected camera must not be stopped twice") }
        active = 7
        stopCameraIfCurrent(7, { active }) {
            active = 9
            throw BackendFailure("device session changed")
        }
        assertEquals(9L, active)
    }

    @Test fun currentStreamFailuresAndCancellationStillPropagate() {
        assertThrows(BackendFailure::class.java) {
            runBlocking { stopCameraIfCurrent(7, { 7 }) { throw BackendFailure("failed") } }
        }
        assertThrows(CancellationException::class.java) {
            runBlocking { stopCameraIfCurrent(7, { 7 }) { throw CancellationException() } }
        }
    }

    @Test fun cloudRetryKeepsRouteAndNearbyRetryStillRefreshesAddress() = runBlocking {
        val cloud = Device("same", "camera", "cloud://device", "Cloud")
        val local = Device("same", "camera", "camera.local", "LAN", requiresMTLS = true)
        assertSame(cloud, cloud.retryTarget { error("Cloud retries should not wait for discovery") })
        val moved = local.retryTarget { listOf(local.copy(selector = "new.local", requiresMTLS = false)) }
        assertEquals("new.local", moved.selector)
        assertTrue(moved.requiresMTLS)
    }
}
