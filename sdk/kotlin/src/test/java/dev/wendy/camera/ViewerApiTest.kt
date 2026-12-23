package dev.wendy.camera

import androidx.compose.runtime.Composable
import androidx.compose.ui.Modifier
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.first
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNotSame
import org.junit.Test

class ViewerApiTest {
    @Test fun closedOwnerSuppressesLateSignInAndTransportFailures() {
        val session = MutableStateFlow<AccountState>(AccountState.Closed)
        for (reason in listOf(Failure.SIGN_IN, Failure.DISCONNECTED)) {
            val late = session.failureFor(AccountState.SignedOut, CameraException(reason))
            assertEquals(Failure.CLOSED, late.reason)
            assertEquals(AccountState.Closed, session.value)
        }
    }

    @Test fun typedVideoIsColdAndDoesNotResolveUntilCollected() {
        // No native library loaded in this JVM. Resolving a handle here would fail.
        val device = Device(0)
        val camera = Camera("front", "Camera")
        assertNotSame(device.video(camera), device.video(camera))
    }

    // Compile the same entry points the external screen uses, including
    // named arguments and a trailing callback for both source types.
    private suspend fun consume(account: Account, asset: Asset) {
        account.connect(asset).use { device ->
            val camera = device.cameras().first()
            device.open(camera).use { stream -> stream.next() }
            device.video(camera).first()
        }
    }

    @Composable
    private fun Screen(device: Device, camera: Camera, failure: (Failure) -> Unit) {
        CameraView(device, camera, Modifier, reconnectOnStall = true) { failure(it) }
        CameraView(device, camera.id, onFailure = failure)
    }
}
