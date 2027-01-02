package dev.wendy.vpn

import dev.wendy.kit.*
import dev.wendy.ui.*

import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.content.Intent
import android.net.VpnService
import android.os.ParcelFileDescriptor
import android.system.OsConstants
import android.util.Base64
import kotlinx.coroutines.*
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import org.json.JSONObject

enum class VpnPhase { Disconnected, Connecting, Connected, Disconnecting }
data class VpnRoute(val name: String, val address: String, val host: String)

// Android can establish a DNS-only tunnel before the first peer is discovered.
internal fun connectedVpnStatus(hasDeviceRoutes: Boolean, internetBackup: Boolean): String = when {
    internetBackup -> "Connected · Using mesh internet backup"
    !hasDeviceRoutes -> "VPN on · Waiting for devices"
    else -> "Connected"
}

/** The same automatic mesh controller and internet backup policy as iOS. */
class WendyVpnService : VpnService() {
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.IO)
    @Volatile private var job: Job? = null
    @Volatile private var nativeCancellation: Job? = null
    private val backend get() = (application as WendyApplication).backend

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        if (intent?.action == STOP) { disconnect(); return START_NOT_STICKY }
        if (job != null) return START_NOT_STICKY
        // Android's Always-on VPN starts the service with the VpnService action
        // (or none after a restart). It then uses the account last chosen in the app.
        val systemStart = intent == null || intent.action == SERVICE_INTERFACE
        if (intent?.action != START && !systemStart) { stopSelf(); return START_NOT_STICKY }
        val selection = getSharedPreferences("selection", 0)
        val account = if (systemStart) selection.getString("account", "").orEmpty() else intent.getStringExtra(ACCOUNT).orEmpty()
        val organization = if (systemStart) selection.getString("organization", "").orEmpty() else intent.getStringExtra(ORGANIZATION).orEmpty()
        _alwaysOn.value = isAlwaysOn(); _lockdown.value = isLockdownEnabled()
        // Without an account the embedded broker stays off and the mesh would have no devices.
        if (systemStart && account.isEmpty()) {
            _failure.value = "Always-on VPN could not start because no Wendy account is selected. Sign in to Wendy, then turn VPN on."
            stopSelf(); return START_NOT_STICKY
        }
        getSystemService(NotificationManager::class.java).createNotificationChannel(
            NotificationChannel("network", "Wendy network", NotificationManager.IMPORTANCE_LOW))
        startForeground(1, notification("Connecting to mesh"))
        job = scope.launch(start = CoroutineStart.UNDISPATCHED) {
            // A replacement Service cannot start its engine until the previous
            // instance has drained its packet workers and released the backend.
            sessionLock.withLock {
                (application as WendyApplication).vpnEngaged = true
                _phase.value = VpnPhase.Connecting
                _failure.value = null
                var tunnel: ParcelFileDescriptor? = null
                try {
                    backend.initialize()
                    var config = backend.call("StartVPN", account, organization).obj()
                    while (isActive) {
                        ensureActive()
                        val settings = VpnNetworkSettings.parse(config)
                        val next = establishTunnel(settings)
                        tunnel?.close()
                        tunnel = next
                        _activeRoutes.value = config.list("routes").map { VpnRoute(it.text("name"), it.text("address"), it.text("host")) }
                        _internetBackup.value = settings.internetBackup
                        _phase.value = VpnPhase.Connected
                        _alwaysOn.value = isAlwaysOn(); _lockdown.value = isLockdownEnabled()
                        startForeground(1, notification(connectedVpnStatus(_activeRoutes.value.isNotEmpty(), settings.internetBackup)))
                        config = awaitConfiguration(next)
                    }
                } catch (e: CancellationException) { throw e }
                catch (e: Exception) {
                    // Disconnecting cancels the native session, which fails its pending call.
                    // In lockdown, Android blocks this app's own traffic, which the mesh broker needs.
                    if (isActive) _failure.value = if (isLockdownEnabled()) "Turn off “Block connections without VPN” for Wendy in Android settings. Wendy needs your normal network to reach the mesh."
                        else e.message ?: "VPN connection failed"
                }
                finally {
                    _phase.value = VpnPhase.Disconnecting
                    // Packet workers have stopped before their descriptor is
                    // closed, avoiding blocked reads and descriptor reuse races.
                    withContext(NonCancellable) {
                        try { tunnel?.close() } catch (_: Exception) {}
                        try {
                            nativeCancellation?.join()
                            backend.call("StopVPN")
                            val app = application as WendyApplication
                            app.mobileRuntime.pauseAfterVpn { app.visible }
                        } catch (e: Exception) { _failure.value = e.message ?: "VPN cleanup failed" }
                        _activeRoutes.value = emptyList()
                        _internetBackup.value = false
                        (application as WendyApplication).vpnEngaged = false
                        _phase.value = VpnPhase.Disconnected
                        stopForeground(STOP_FOREGROUND_REMOVE)
                        stopSelf()
                    }
                }
            }
        }
        return START_NOT_STICKY
    }

    private fun establishTunnel(settings: VpnNetworkSettings): ParcelFileDescriptor {
        val configure = PendingIntent.getActivity(this, 1,
            (application as WendyApplication).notificationIntent().setAction(OPEN), PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE)
        val builder = Builder().setSession("Wendy mesh").setMtu(settings.mtu)
            .addAddress(settings.address4, 32).addDnsServer("100.64.0.53")
            // The embedded broker, resolver and reachability probes must use
            // the physical network even while the mesh supplies internet.
            .addDisallowedApplication(packageName).setConfigureIntent(configure).setBlocking(false)
            // Only device routes and DNS use the tunnel by default, so other apps
            // keep the underlying network's metered state.
            .setMetered(false)
        if (settings.address6 != null) builder.addAddress(settings.address6, 128)
        else builder.allowFamily(OsConstants.AF_INET6)
        settings.routes.forEach { (address, prefix) -> builder.addRoute(address, prefix) }
        return builder.establish() ?: error("VPN permission was not granted")
    }

    private suspend fun awaitConfiguration(tunnel: ParcelFileDescriptor): JSONObject = coroutineScope {
        val pump = launch {
            pumpVpnPackets(tunnel.fileDescriptor,
                receive = { (backend.call("VPNRead") as? String)?.let { Base64.decode(it, Base64.DEFAULT) } },
                send = { backend.call("VPNWrite", Base64.encodeToString(it, Base64.NO_WRAP)); Unit })
        }
        try {
            var next: JSONObject? = null
            while (next == null) {
                delay(5000)
                next = backend.call("RefreshVPN") as? JSONObject
            }
            next
        } finally { withContext(NonCancellable) { pump.cancelAndJoin() } }
    }

    private fun notification(detail: String): Notification {
        val stop = PendingIntent.getService(this, 0, Intent(this, WendyVpnService::class.java).setAction(STOP), PendingIntent.FLAG_IMMUTABLE)
        val open = PendingIntent.getActivity(this, 1, (application as WendyApplication).notificationIntent().setAction(OPEN), PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE)
        return Notification.Builder(this, "network").setSmallIcon((application as WendyApplication).notificationIcon)
            .setContentTitle("Wendy mesh VPN").setContentText(detail).setContentIntent(open).setOngoing(true)
            .addAction(Notification.Action.Builder(null, "Disconnect", stop).build()).build()
    }

    private fun cancelNativeRefresh() {
        if (nativeCancellation == null && phase.value != VpnPhase.Disconnected) {
            nativeCancellation = scope.launch(NonCancellable) {
                try { backend.call("CancelVPN") } catch (_: Exception) {}
            }
        }
    }
    private fun disconnect() {
        cancelNativeRefresh()
        job?.cancel()
        stopSelf()
    }
    override fun onRevoke() { mainExecutor.execute { disconnect() } }
    override fun onDestroy() { cancelNativeRefresh(); scope.cancel(); super.onDestroy() }

    companion object {
        const val STOP = "dev.wendy.android.STOP_VPN"
        const val OPEN = "dev.wendy.android.OPEN_VPN"
        const val START = "dev.wendy.android.START_VPN"
        const val ACCOUNT = "account"
        const val ORGANIZATION = "organization"
        private val sessionLock = Mutex()
        private val _phase = MutableStateFlow(VpnPhase.Disconnected)
        val phase = _phase.asStateFlow()
        private val _internetBackup = MutableStateFlow(false)
        val internetBackup = _internetBackup.asStateFlow()
        private val _activeRoutes = MutableStateFlow<List<VpnRoute>>(emptyList())
        val activeRoutes = _activeRoutes.asStateFlow()
        val engaged: Boolean get() = phase.value != VpnPhase.Disconnected
        /** Whether Android's Always-on VPN and its lockdown were set for Wendy when the service last ran. */
        private val _alwaysOn = MutableStateFlow(false)
        val alwaysOn = _alwaysOn.asStateFlow()
        private val _lockdown = MutableStateFlow(false)
        val lockdown = _lockdown.asStateFlow()
        private val _failure = MutableStateFlow<String?>(null)
        val failure = _failure.asStateFlow()
    }
}
