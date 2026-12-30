package example.connections

import dev.wendy.kit.*
import dev.wendy.ui.*
import dev.wendy.vpn.*
import dev.wendy.kit.DiscoveredDevice as Device

import android.content.Intent
import android.os.Bundle
import androidx.activity.ComponentActivity
import androidx.activity.compose.setContent
import androidx.compose.foundation.layout.*
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.ui.Modifier
import androidx.compose.ui.unit.dp
import dev.wendy.kit.rememberCameraViewState

class MainActivity : ComponentActivity() {
    private var showVpn by mutableStateOf(false)

    override fun onNewIntent(intent: Intent) {
        super.onNewIntent(intent)
        if (intent.action == WendyVpnService.OPEN) showVpn = true
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        if (savedInstanceState == null) showVpn = intent.action == WendyVpnService.OPEN
        setContent {
            MaterialTheme {
                WendySession { model ->
                    val playback by rememberCameraViewState().playback.collectAsState()
                    LaunchedEffect(model.browserURL) {
                        model.browserURL?.let { url ->
                            model.browserURL = null
                            model.openLink(this@MainActivity, url)
                        }
                    }
                    var destination by rememberSaveable { mutableStateOf<String?>(null) }
                    LaunchedEffect(showVpn) {
                        if (showVpn) {
                            destination = "Private network"
                            showVpn = false
                        }
                    }
                    Column(Modifier.safeDrawingPadding().padding(24.dp)) {
                        Text("Connections", style = MaterialTheme.typography.headlineMedium)
                        for (name in listOf("Organization", "Device setup", "Private network")) {
                            Button(enabled = model.initialized, onClick = { destination = name }) { Text(name) }
                        }
                        model.selected?.let { Text(it.title) }
                        Text("Camera: ${playback.phase}")
                        model.error?.let { Text(PresentedFailure(it).message) }
                    }
                    destination?.let { name ->
                        val dismiss = { destination = null }
                        NavigationSheet(name, dismiss) {
                            when (name) {
                                "Organization" -> OrganizationScreen(model)
                                "Device setup" -> NearbySetupScreen(model, open = { model.connect(it) }, done = dismiss)
                                "Private network" -> VpnScreen(model, done = dismiss)
                            }
                        }
                    }
                }
            }
        }
    }
}
