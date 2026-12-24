package dev.wendy.sites

import dev.wendy.kit.*
import dev.wendy.ui.*

import androidx.compose.runtime.*
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.delay
import kotlinx.coroutines.isActive

/** The connected gateway's identity and its camera records, refreshed every five seconds (iOS MobileSiteCoverageScene). */
class SiteCameraRecords(val gateway: SiteGatewayIdentity = SiteGatewayIdentity(), val records: List<SiteCameraMetadata> = emptyList(), val session: Long = 0, val checked: Boolean = false, val error: String? = null) {
    fun geometry(model: WendyModel, site: StoredSite): Map<String, SiteCameraGeometry> {
        if (session == 0L || session != model.session) return emptyMap()
        val now = System.currentTimeMillis()
        return site.site.cameras.mapNotNull { camera -> SiteCoverage.geometry(camera, site.site, records, gateway, now)?.let { camera.id to it } }.toMap()
    }
}

/**
 * Reads the camera records of the connected gateway while [active]. [assets] limits it to a site's devices;
 * [known] skips the identity lookup when the caller already resolved it.
 */
@Composable
fun rememberSiteCameraRecords(model: WendyModel, active: Boolean, assets: List<SiteAsset>? = null, known: SiteGatewayIdentity? = null, refresh: Int = 0): SiteCameraRecords {
    var state by remember { mutableStateOf(SiteCameraRecords()) }
    val visible = LocalPageVisible.current
    LaunchedEffect(model.session, active && visible, known, refresh) {
        state = SiteCameraRecords()
        val session = model.session
        val device = model.selected
        if (!active || !visible) return@LaunchedEffect
        if (session == 0L || device == null) { state = SiteCameraRecords(checked = true); return@LaunchedEffect }
        if (assets != null && assets.none { !it.robot && it.id == recordingDeviceID(device) }) { state = SiteCameraRecords(checked = true); return@LaunchedEffect }
        val gateway = try {
            known ?: run {
                val info = model.backend.call("DeviceInfo", session).obj(); val enrollment = model.backend.call("DeviceEnrollment", session).obj()
                SiteGatewayIdentity.resolve(SiteGatewayIdentity.cloud(device.selector), enrollment.flag("Enrolled"), enrollment.text("OrganizationID"), enrollment.text("DeviceID"), info.text("serial_number", "serial"))
            }
        } catch (e: CancellationException) { throw e } catch (_: Exception) { state = SiteCameraRecords(checked = true, error = "Could not check the camera’s device identity."); return@LaunchedEffect }
        if (session != model.session) return@LaunchedEffect
        state = SiteCameraRecords(gateway, session = session)
        while (isActive && session == model.session) {
            state = try { SiteCameraRecords(gateway, model.cameraMetadata(session), session, true) }
            catch (e: CancellationException) { throw e } catch (_: Exception) { SiteCameraRecords(gateway, emptyList(), session, true, "Camera alignment unavailable. Reconnect to the camera and try again.") }
            delay(5000)
        }
    }
    return state
}
