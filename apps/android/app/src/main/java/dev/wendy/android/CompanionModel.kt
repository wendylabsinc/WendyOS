package dev.wendy.android

import dev.wendy.kit.*
import dev.wendy.ui.*
import dev.wendy.sites.*
import dev.wendy.vpn.*
import dev.wendy.kit.DiscoveredDevice as Device

import android.app.Application
import androidx.compose.runtime.*
import androidx.lifecycle.viewModelScope
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.outlined.*
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.vector.ImageVector

enum class Lens(val title: String, val icon: ImageVector, val color: Color, val choice: String, val summary: String) {
    Devices("Devices", Icons.Outlined.Memory, LensStyle.green, "I build with devices", "Pis, Jetsons and sensors: apps, logs, updates"),
    Robots("Robots", Icons.Outlined.SmartToy, LensStyle.robots, "I work on robots", "Go2, G1, arms, drones: health, missions, sim"),
    Sites("Sites", Icons.Outlined.Business, LensStyle.sites, "I run a site", "Rooms and warehouses: what’s happening, alerts");
    /** The lens name's color on its tile, lightened in dark mode where the brand color is too dim. */
    val textColor: Color @Composable get() = when (this) { Devices -> LensStyle.accent; Robots -> color; Sites -> if (LensStyle.isDark) Color(0xFFA9B9D9) else color }
    companion object { fun of(name: String?) = entries.firstOrNull { it.name == name } }
}

class CompanionModel(app: Application) : WendyModel(app) {
    private val preferences = app.getSharedPreferences("selection", 0)
    var requestChat by mutableStateOf(false)
    /** The lens Home is built around; chosen on first launch and in Settings (iOS wendy.primaryLens). */
    var primaryLens by mutableStateOf(Lens.of(preferences.getString("primaryLens", null))); private set
    fun choosePrimaryLens(lens: Lens) { primaryLens = lens; preferences.edit().putString("primaryLens", lens.name).apply() }
    /** System, Light or Dark (iOS wendy.appearance). */
    var appearance by mutableStateOf(preferences.getString("appearance", "System") ?: "System"); private set
    fun chooseAppearance(value: String) { appearance = value; preferences.edit().putString("appearance", value).apply() }

    var chat by mutableStateOf<DeviceChat?>(null)
        private set

    override fun onConnected(resolved: Device) {
        this.chat = DeviceChat(this, session, viewModelScope, AskWendyStores.credentials(getApplication())).also { chat ->
            // Remember devices with verified models for Ask Wendy, in this account and organization only.
            val remembered = AskWendyStores.remembered(getApplication())
            val aiAccount = account; val aiOrganization = organization
            chat.onDeviceDiscovery = { models -> if (account == aiAccount && organization == aiOrganization) remembered.discovered(resolved, models, aiAccount, aiOrganization) }
            chat.onDeviceModelUsed = { name -> if (account == aiAccount && organization == aiOrganization) remembered.used(recordingDeviceID(resolved), name, aiAccount, aiOrganization) }
        }
    }

    override fun onDeviceCleared() {
        chat?.stop()
        chat = null
    }
}

val WendyModel.deviceChat get() = (this as? CompanionModel)?.chat

class CompanionApplication : WendyApplication() {
    override val notificationIcon get() = R.drawable.ic_wendy_foreground
}
