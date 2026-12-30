package dev.wendy.vpn

import dev.wendy.kit.*
import dev.wendy.ui.*
import dev.wendy.kit.DiscoveredDevice as Device

import android.Manifest
import android.app.Activity
import android.content.Intent
import android.net.VpnService
import android.os.Build
import android.content.pm.PackageManager
import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.activity.result.contract.ActivityResultContracts
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.verticalScroll
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.outlined.Lan
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.unit.dp
import androidx.core.content.ContextCompat
import kotlinx.coroutines.delay
import org.json.JSONObject

@Composable fun VpnScreen(model: WendyModel, done: () -> Unit) {
    val context = LocalContext.current
    val phase by WendyVpnService.phase.collectAsState()
    val failure by WendyVpnService.failure.collectAsState()
    val routes by WendyVpnService.activeRoutes.collectAsState()
    val internetBackup by WendyVpnService.internetBackup.collectAsState()
    val nearby = rememberRemote(model, "Nearby")
    val visible = LocalPageVisible.current
    LaunchedEffect(nearby, visible) { while (visible) { delay(5000); if (!nearby.loading) nearby.refresh() } }
    var pending by rememberSaveable { mutableStateOf<String?>(null) }
    var starting by remember { mutableStateOf(false) }
    var localError by rememberSaveable { mutableStateOf<String?>(null) }
    val changing = pending != null || starting || phase == VpnPhase.Connecting || phase == VpnPhase.Disconnecting

    fun start(request: String) {
        try {
            val value = JSONObject(request)
            starting = true
            ContextCompat.startForegroundService(context, Intent(context, WendyVpnService::class.java).setAction(WendyVpnService.START)
                .putExtra(WendyVpnService.ACCOUNT, value.getString("account"))
                .putExtra(WendyVpnService.ORGANIZATION, value.getString("organization")))
        } catch (e: Exception) { starting = false; localError = e.message ?: "Could not start VPN" }
    }
    LaunchedEffect(phase, failure) { if (phase != VpnPhase.Disconnected || failure != null) starting = false }
    val permission = rememberLauncherForActivityResult(ActivityResultContracts.StartActivityForResult()) { result ->
        val request = pending
        pending = null
        if (result.resultCode == Activity.RESULT_OK && request != null) start(request)
        else localError = "VPN permission was not granted. Turn VPN on to try again."
    }
    fun requestVpnPermission(request: String) {
        try {
            val intent = VpnService.prepare(context)
            if (intent == null) { pending = null; start(request) }
            else { pending = request; permission.launch(intent) }
        } catch (e: Exception) { pending = null; localError = e.message ?: "Could not request VPN permission" }
    }
    val bluetooth = rememberLauncherForActivityResult(ActivityResultContracts.RequestMultiplePermissions()) { grants ->
        // Notifications only show the VPN's status and controls, so a denial does not stop it.
        if (grants.filterKeys { it != Manifest.permission.POST_NOTIFICATIONS }.values.any { !it }) localError = "Bluetooth access is off. Mesh will use available network connections."
        pending?.let { requestVpnPermission(it) }
    }
    Column(Modifier.verticalScroll(rememberScrollState()).padding(20.dp), verticalArrangement = Arrangement.spacedBy(16.dp)) {
        PageTitle("Wendy VPN", "All your devices over mesh.")
        SectionCard("Mesh") {
            Row(verticalAlignment = Alignment.CenterVertically) {
                Text("VPN", Modifier.weight(1f))
                Switch(checked = starting || pending != null || phase == VpnPhase.Connecting || phase == VpnPhase.Connected,
                    enabled = !changing, onCheckedChange = { enabled ->
                        localError = null
                        if (!enabled) {
                            context.startService(Intent(context, WendyVpnService::class.java).setAction(WendyVpnService.STOP))
                        } else {
                            val request = json("account" to model.account, "organization" to model.organization).toString()
                            val permissions = if (Build.VERSION.SDK_INT >= 31)
                                arrayOf(Manifest.permission.BLUETOOTH_SCAN, Manifest.permission.BLUETOOTH_CONNECT)
                            else arrayOf(Manifest.permission.ACCESS_FINE_LOCATION)
                            // Android 13+ hides the notification that opens or stops the VPN until it is allowed.
                            val requested = if (Build.VERSION.SDK_INT >= 33) permissions + Manifest.permission.POST_NOTIFICATIONS else permissions
                            if (requested.any { context.checkSelfPermission(it) != PackageManager.PERMISSION_GRANTED }) {
                                pending = request
                                bluetooth.launch(requested)
                            } else requestVpnPermission(request)
                        }
                    })
            }
            Text(when {
                pending != null -> "Waiting for VPN permission…"
                starting || phase == VpnPhase.Connecting -> "Connecting…"
                phase == VpnPhase.Disconnecting -> "Disconnecting…"
                phase == VpnPhase.Connected && internetBackup -> "Connected · Using mesh internet backup"
                phase == VpnPhase.Connected -> "Connected"
                else -> "Off"
            }, color = MaterialTheme.colorScheme.onSurfaceVariant)
            if (changing) LinearProgressIndicator(Modifier.fillMaxWidth())
            (localError ?: failure)?.let { FailureNote(it) }
        }
        val alwaysOn by WendyVpnService.alwaysOn.collectAsState()
        val lockdown by WendyVpnService.lockdown.collectAsState()
        SectionCard("Always-on VPN") {
            Text(if (alwaysOn) "Android keeps Wendy VPN connected and starts it after a restart, using the account selected here."
                else "Android can keep Wendy VPN connected and start it after a restart. Turn on Always-on VPN for Wendy in Android’s VPN settings.")
            Text("Leave “Block connections without VPN” off. Wendy reaches the mesh over your normal network.", style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant)
            if (lockdown) Text("“Block connections without VPN” is on, so the mesh cannot connect.", style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.error)
            OutlinedButton(onClick = { try { context.startActivity(Intent(android.provider.Settings.ACTION_VPN_SETTINGS)) } catch (e: Exception) { localError = e.message } }) { Text("Open VPN settings") }
        }
        SectionCard("Automatic internet backup") {
            Text("If your normal internet goes down, Wendy uses an available mesh uplink and switches back when it recovers.")
        }
        SectionCard("All devices over mesh") {
            val names = if (phase == VpnPhase.Connected) routes.map { DeviceDisplayName.title(it.name.ifBlank { "Device" }) }
                else nearby.value.items().map(Device::parse).filter { it.selector.startsWith("mesh:") }.map { it.title }
            names.forEach { name -> Row(horizontalArrangement = Arrangement.spacedBy(10.dp), verticalAlignment = Alignment.CenterVertically) { Icon(Icons.Outlined.Lan, null, Modifier.size(18.dp), tint = MaterialTheme.colorScheme.onSurfaceVariant); Text(name) } }
            if (names.isEmpty()) Text("Mesh devices appear here automatically.", color = MaterialTheme.colorScheme.onSurfaceVariant)
        }
    }
}
