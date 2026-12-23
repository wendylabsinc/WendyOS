package dev.wendy.android

import android.app.Application
import android.content.Intent
import androidx.core.content.ContextCompat
import androidx.compose.runtime.*
import androidx.lifecycle.AndroidViewModel
import androidx.lifecycle.viewModelScope
import dev.wendy.camera.platform.HostEvent
import dev.wendy.camera.platform.PreviewTransport
import dev.wendy.camera.platform.hostEvents
import kotlinx.coroutines.*
import kotlinx.coroutines.flow.first
import org.json.JSONArray
import org.json.JSONObject
import java.util.concurrent.atomic.AtomicLong

/** One line of the Activity tab: a connection or an app state change, as on iOS. */
data class ExperienceEvent(val id: Long, val deviceID: String, val deviceName: String, val title: String, val kind: String, val time: Long = System.currentTimeMillis())

/** Activity-scoped account, discovery and device state. Create through ViewModelProvider. */
open class WendyModel(app: Application) : AndroidViewModel(app) {
    /** Called after the device session becomes active. */
    protected open fun onConnected(resolved: Device) {}
    /** Release extra device resources when disconnecting or switching targets. */
    protected open fun onDeviceCleared() {}
    val backend = (app as WendyApplication).backend
    private val mobileRuntime = (app as WendyApplication).mobileRuntime
    private val runtimeOwner = mobileRuntime.claim()
    private suspend fun setMobileState(active: Boolean, account: String, organization: String) {
        if (!mobileRuntime.update(runtimeOwner, active, account, organization)) throw CancellationException("Activity runtime was replaced")
    }
    private fun invalidateInventory() {
        accountSelection.invalidate()
        nearbyLoading = false
        cloudLoading = false
    }
    var initialized by mutableStateOf(false); private set
    /** True only after the backend has activated the current account scope. */
    val mobileReady get() = accountSelection.ready
    // Nearby (LAN, mesh, USB) and Cloud devices are separate lists, as on iOS.
    var nearbyDevices by mutableStateOf(emptyList<Device>()); private set
    var cloudDevices by mutableStateOf(emptyList<Device>()); private set
    var nearbyError by mutableStateOf<String?>(null); private set
    var cloudError by mutableStateOf<String?>(null); private set
    var nearbyLoaded by mutableStateOf(false); private set
    var cloudLoaded by mutableStateOf(false); private set
    var nearbyLoading by mutableStateOf(false); private set
    var cloudLoading by mutableStateOf(false); private set
    /** Cloud presence for the selected organization, with when it was read; stale after a minute. */
    var presence by mutableStateOf<List<FleetDevice>?>(null); private set
    var presenceError by mutableStateOf(""); private set
    var presenceAt by mutableLongStateOf(0L); private set
    val devices get() = (nearbyDevices + cloudDevices).distinctBy { it.selector }
    var selected by mutableStateOf<Device?>(null); private set
    var session by mutableLongStateOf(0); private set
    var lite by mutableStateOf(false); private set
    var connecting by mutableStateOf(false); private set
    /** The last connection failure for [selected]. The device page shows it instead of an alert. */
    var detailError by mutableStateOf<String?>(null); private set
    var canForgetIdentity by mutableStateOf(false); private set
    var error by mutableStateOf<String?>(null)
    var busy by mutableIntStateOf(0); private set
    private val accountSelection = MobileAccountSelection()
    private val inventoryGeneration get() = accountSelection.generation
    private var inventory by mutableStateOf(MobileAccounts())
    val account get() = inventory.account
    val organization get() = inventory.organization
    val accounts get() = inventory.accounts
    val organizations get() = inventory.organizations
    /** Set when the VPN notification or system VPN settings reopen the Activity. */
    var requestVpnPage by mutableStateOf(false)
    var browserURL by mutableStateOf<String?>(null)
    var appURL by mutableStateOf<String?>(null)
    /** The app and device whose page [appURL] shows, for the browser's header. */
    var appPage by mutableStateOf<Pair<String, String>?>(null)
    /** A link the activity should open; loopback app links stay in the in-app browser. */
    var linkRequest by mutableStateOf<String?>(null)
    var loginPending by mutableStateOf(false); private set
    var requestNearbySetup by mutableStateOf(false)
    /** Request the host’s settings screen. */
    var requestSettings by mutableStateOf(false)
    /** Increments each time the app returns to the foreground, so pages can refresh. */
    var foregroundGeneration by mutableIntStateOf(0); private set
    var experienceEvents by mutableStateOf(emptyList<ExperienceEvent>()); private set

    // Apps on the selected device.
    var apps by mutableStateOf(emptyList<DeviceApp>()); private set
    var appsError by mutableStateOf<String?>(null); private set
    var appActions by mutableStateOf(emptySet<String>()); private set
    var appDeletion by mutableStateOf<String?>(null)
    var showHiddenApps by mutableStateOf(false)
    private var hiddenApps by mutableStateOf(emptyMap<String, Set<String>>())
    val hiddenAppCount get() = apps.count { isAppHidden(it.name) }
    val visibleApps get() = apps.filter { showHiddenApps || !isAppHidden(it.name) }

    // Cameras on the selected device. Tiles own their streams.
    var cameras by mutableStateOf(emptyList<JSONObject>()); private set
    /** The session whose apps and cameras have been read at least once. */
    var detailsSession by mutableLongStateOf(0L); private set
    var camerasError by mutableStateOf<String?>(null); private set
    val cameraEvents = mutableStateMapOf<Long, JSONObject>()
    val videoConsumers = mutableMapOf<Long, (JSONObject) -> Unit>()

    // Logs. One stream at a time, filtered by [logApp].
    var logApp by mutableStateOf("")
    var logs by mutableStateOf(emptyList<LogEntry>())
    var logError by mutableStateOf<String?>(null); private set
    private var logStream = 0L

    private val ids = AtomicLong(1)
    private var connectionGeneration = 0L
    /** True while the activity is started; background work stops otherwise. */
    var inForeground by mutableStateOf(false); private set
    private var lifecycleJob: Job? = null
    private var eventJob: Job? = null
    private var maintainJob: Job? = null
    private val preferences = app.getSharedPreferences("selection", 0)
    private val appPreferences = app.getSharedPreferences("apps", 0)

    init {
        hiddenApps = appPreferences.all.mapNotNull { (key, value) -> (value as? String)?.let { key to JSONArray(it).let { a -> (0 until a.length()).map(a::optString).toSet() } } }.toMap()
        viewModelScope.launch {
            AuthSessionService.running.collect { running ->
                if (!running) { loginPending = false; browserURL = null }
                updateEventReader()
            }
        }
        viewModelScope.launch {
            AuthSessionService.failure.collect { if (it != null) error = it }
        }
        viewModelScope.launch {
            try {
                backend.initialize(); initialized = true
                inventory = MobileAccounts(
                    account = preferences.getString("account", "").orEmpty(),
                    organization = preferences.getString("organization", "").orEmpty(),
                )
                if (inForeground) activate() else refreshAccounts()
            } catch (e: Exception) { error = e.message }
        }
    }
    fun nextID(): Long = ids.getAndIncrement()
    fun task(block: suspend () -> Unit) {
        viewModelScope.launch {
            busy++
            try { block() } catch (e: CancellationException) { throw e }
            catch (e: Exception) { error = e.message ?: "Request failed" }
            finally { busy-- }
        }
    }
    private fun recordExperience(title: String, kind: String, device: Device) {
        val recent = experienceEvents.firstOrNull()
        if (recent != null && recent.deviceID == device.id && recent.title == title && System.currentTimeMillis() - recent.time < 60_000) return
        experienceEvents = (listOf(ExperienceEvent(nextID(), device.id, device.title, title, kind)) + experienceEvents).take(100)
    }
    /** Records a user action on the selected device in the Activity tab. */
    fun record(message: String) { selected?.let { recordExperience(message, "action", it) } }

    suspend fun refreshAccounts(localOnly: Boolean = false): Boolean {
        val refreshed = accountSelection.refresh(
            current = { inventory },
            loadAccounts = { backend.call("Accounts").items() },
            loadOrganizations = { if (localOnly) emptyList() else backend.call("Organizations", it).items() },
            publish = ::publishAccounts,
        )
        return refreshed && inForeground && accountSelection.activate {
            setMobileState(true, account, organization)
        }
    }

    private fun publishAccounts(next: MobileAccounts) {
        if (next.account != account || next.organization != organization) {
            check(!getApplication<WendyApplication>().vpnEngaged) { "Disconnect the Wendy VPN before changing accounts or organizations." }
            invalidateInventory()
            invalidateConnection()
            selected = null
            detailError = null
            experienceEvents = emptyList()
            nearbyDevices = emptyList(); nearbyLoaded = false; nearbyError = null
            cloudDevices = emptyList(); cloudLoaded = false; cloudError = null; presence = null
        }
        inventory = next
        preferences.edit().putString("account", account).putString("organization", organization).apply()
    }

    private suspend fun completeSignIn(payload: String) {
        val saved = JSONObject(payload)
        check(!getApplication<WendyApplication>().vpnEngaged) { "Disconnect the Wendy VPN before changing accounts or organizations." }
        invalidateInventory()
        accountSelection.signedIn(saved.getString("Context"), saved.getString("Organization"))
        if (refreshAccounts(localOnly = true)) refresh()
    }

    fun chooseAccount(id: String, org: String = "") = task {
        check(!getApplication<WendyApplication>().vpnEngaged) { "Disconnect the Wendy VPN before changing accounts or organizations." }
        accountSelection.chosen()
        publishAccounts(MobileAccounts(id, org, accounts, if (account == id) organizations else emptyList()))
        if (refreshAccounts()) refresh()
    }
    suspend fun refresh() { refreshNearby(); if (organization.isNotEmpty()) refreshCloud() }
    suspend fun refreshNearby() {
        val generation = accountSelection.activeGeneration ?: return
        nearbyLoading = true
        try {
            val devices = backend.call("Nearby").items().map(Device::parse)
            if (generation != inventoryGeneration) return
            nearbyDevices = devices; nearbyError = null; nearbyLoaded = true
        } catch (e: CancellationException) { throw e }
        catch (e: Exception) { if (generation == inventoryGeneration) nearbyError = e.message }
        finally { if (generation == inventoryGeneration) nearbyLoading = false }
    }
    suspend fun refreshCloud() {
        val generation = accountSelection.activeGeneration ?: return
        val account = account; val org = organization
        if (org.isEmpty()) { cloudDevices = emptyList(); cloudLoaded = false; presence = null; return }
        cloudLoading = true
        try {
            val values = backend.call("Cloud").items().map(Device::parse)
            if (generation == inventoryGeneration) { cloudDevices = values; cloudError = null; cloudLoaded = true }
        } catch (e: CancellationException) { throw e }
        catch (e: Exception) { if (generation == inventoryGeneration) cloudError = e.message }
        finally { if (generation == inventoryGeneration) cloudLoading = false }
        if (generation != inventoryGeneration) return
        try {
            val fleet = backend.call("Fleet", account, org).obj()
            if (generation == inventoryGeneration) {
                presence = fleet.list("Devices").map { FleetDevice(it.text("ID"), it.text("Name"), it.text("Selector"), it.text("SiteID"), it.text("Site"), it.text("Hardware"), it.text("Address"), it.flag("Online"), it.flag("Lite")) }
                presenceError = fleet.text("PresenceError"); presenceAt = System.currentTimeMillis()
            }
        } catch (e: CancellationException) { throw e } catch (_: Exception) { if (generation == inventoryGeneration) presence = null }
    }
    /** Whether Cloud presence is fresh enough to call a device offline (iOS: under a minute old, no presence error). */
    fun isOffline(device: Device): Boolean {
        if (!device.selector.startsWith("cloud://") || selected?.selector == device.selector && session != 0L) return false
        val rows = presence ?: return false
        if (cloudError != null || presenceError.isNotEmpty() || System.currentTimeMillis() - presenceAt > 60_000) return false
        return rows.firstOrNull { it.selector == device.selector }?.online == false
    }
    /** Finds a device in the current list, then in Cloud and nearby discovery, without changing the visible list. */
    suspend fun lookupDevice(match: (Device) -> Boolean): Device? {
        val generation = accountSelection.activeGeneration ?: return null
        devices.firstOrNull(match)?.let { return it }
        for (method in listOf("Cloud", "Nearby")) {
            val found = try { backend.call(method).items().map(Device::parse).firstOrNull(match) } catch (e: CancellationException) { throw e } catch (_: Exception) { null }
            if (generation != inventoryGeneration) return null
            if (found != null) return found
        }
        return null
    }

    fun connect(device: Device, forget: Boolean = false) {
        val epoch = ++connectionGeneration
        // Already connected, unless this device now requires mTLS and the open connection did not (iOS AppModel.connect).
        val sameDevice = selected?.selector == device.selector && session != 0L && (!device.requiresMTLS || selected?.requiresMTLS == true)
        if (sameDevice && !forget) return
        selected = device; session = 0; connecting = true; detailError = null; canForgetIdentity = false
        clearDeviceState()
        viewModelScope.launch {
            try {
                val result = backend.call("Connect", device.selector, forget, device.requiresMTLS).obj()
                if (epoch != connectionGeneration || !inForeground) return@launch
                lite = result.flag("lite")
                val resolved = device.copy(lite = lite)
                selected = resolved
                session = result.number("session")
                onConnected(resolved)
                recordExperience("Connected", "connected", resolved)
                refreshDetails()
            } catch (e: CancellationException) { throw e }
            catch (e: Exception) {
                if (epoch != connectionGeneration) return@launch
                canForgetIdentity = (e as? BackendFailure)?.identityRecovery == true
                detailError = e.message ?: "Could not connect"
            } finally { if (epoch == connectionGeneration) connecting = false }
        }
    }
    /** Refreshes the device's address through discovery, then reconnects (iOS retryConnection). */
    fun retryConnection() {
        val device = selected ?: return
        val epoch = connectionGeneration
        connecting = true; detailError = null
        viewModelScope.launch {
            try {
                val current = device.retryTarget {
                    val refreshed = backend.call("Nearby").items().map(Device::parse)
                    if (epoch == connectionGeneration) nearbyDevices = refreshed
                    refreshed
                }
                if (epoch != connectionGeneration) return@launch
                session = 0
                connect(current, false)
            } catch (e: CancellationException) { throw e } catch (e: Exception) {
                if (epoch == connectionGeneration) { connecting = false; detailError = e.message }
            }
        }
    }
    /** Reconnects to the selected device, for example after it restarted. */
    fun reconnect() { val device = selected ?: return; session = 0; connect(device) }
    private fun clearDeviceState() {
        appURL = null; cameraEvents.clear(); apps = emptyList(); appsError = null; cameras = emptyList(); camerasError = null
        logs = emptyList(); logError = null; appActions = emptySet()
        onDeviceCleared()
    }
    private fun invalidateConnection() { connectionGeneration++; session = 0; connecting = false; clearDeviceState() }
    fun disconnect() { invalidateConnection(); selected = null; detailError = null; task { backend.call("Disconnect") } }

    /** Reloads the app and camera lists and records app state changes in Activity. */
    suspend fun refreshDetails() {
        val captured = session
        if (captured == 0L) return
        try {
            val result = if (lite) emptyList() else backend.call("Apps").items().map(DeviceApp::parse)
            if (session != captured) return
            val previous = apps.associate { it.name to it.state }
            selected?.let { device -> result.filter { previous[it.name] != null && previous[it.name] != it.state }.forEach { recordExperience("${it.name} · ${it.state.title.lowercase()}", "app", device) } }
            apps = result; appsError = null
        } catch (e: CancellationException) { throw e } catch (e: Exception) { if (session == captured) appsError = e.message }
        try {
            val result = backend.call("Cameras").items()
            if (session == captured) { cameras = result; camerasError = null }
        } catch (e: CancellationException) { throw e } catch (e: Exception) { if (session == captured) camerasError = e.message }
        if (session == captured) detailsSession = captured
    }
    /**
     * Connects to [device] and waits until its apps and cameras are read or the connection fails
     * (iOS awaits model.connect). Returns whether [device] is the ready, connected device.
     */
    suspend fun connectAndWait(device: Device): Boolean {
        connect(device)
        val epoch = connectionGeneration
        withTimeoutOrNull(70_000) {
            snapshotFlow { Triple(session, connecting, detailError) to detailsSession }.first { (state, details) ->
                val (s, c, e) = state
                epoch != connectionGeneration || (s != 0L && details == s) || (!c && e != null)
            }
        }
        return epoch == connectionGeneration && session != 0L && selected?.selector == device.selector
    }

    // MARK: Apps
    private fun deviceKey() = selected?.id ?: ""
    fun isAppHidden(app: String) = hiddenApps[deviceKey()]?.contains(app) == true
    fun setAppHidden(app: String, hidden: Boolean) {
        val key = deviceKey().ifEmpty { return }
        val names = (hiddenApps[key] ?: emptySet()).let { if (hidden) it + app else it - app }
        hiddenApps = hiddenApps + (key to names)
        appPreferences.edit().putString(key, JSONArray(names.sorted()).toString()).apply()
    }
    fun setAppRunning(app: String, running: Boolean) {
        if (app in appActions) return
        val captured = session
        appActions = appActions + app
        task {
            try {
                backend.call(if (running) "StartApp" else "StopApp", app, captured)
                if (session == captured) refreshDetails()
            } finally { appActions = appActions - app }
        }
    }
    /** Stops then starts an app on the same session (iOS restartApp). */
    fun restartApp(app: String) {
        if (app in appActions) return
        val captured = session
        appActions = appActions + app
        task {
            try {
                backend.call("StopApp", app, captured)
                if (session == captured) backend.call("StartApp", app, captured)
                if (session == captured) refreshDetails()
            } finally { appActions = appActions - app }
        }
    }
    fun requestAppDeletion(app: String) { appDeletion = app }
    fun deleteApp(app: String) {
        val captured = session
        appActions = appActions + app
        task {
            try {
                backend.call("DeleteApp", app, captured)
                record("Removed $app")
                if (session == captured) refreshDetails()
            } finally { appActions = appActions - app }
        }
    }
    /** Opens [app] once the connection [connect] just started is ready (iOS widget portals). */
    fun openAppWhenReady(app: String) {
        val epoch = connectionGeneration
        viewModelScope.launch {
            withTimeoutOrNull(70_000) { snapshotFlow { Triple(session, connecting, detailError) }.first { (s, c, e) -> epoch != connectionGeneration || s != 0L || (!c && e != null) } }
            if (epoch == connectionGeneration && session != 0L && !lite) openApp(app)
        }
    }
    fun openApp(app: String) = task {
        val captured = session
        val url = backend.call("OpenApp", app, captured) as? String ?: return@task
        if (session == captured) { appPage = app to (selected?.title ?: ""); linkRequest = url }
    }

    // MARK: Logs
    /** Streams logs for [logApp] while the caller is active, reconnecting after transient failures. */
    suspend fun observeLogs(clear: Boolean = true) {
        val captured = session
        suspend fun start(clearEntries: Boolean): Long {
            if (clearEntries) logs = emptyList()
            logError = null
            val stream = nextID()
            logStream = stream
            try { backend.call("StartLogs", logApp, stream) } catch (e: CancellationException) { throw e } catch (e: Exception) { if (logStream == stream) logError = e.message }
            return stream
        }
        var owned = start(clear)
        try {
            while (currentCoroutineContext().isActive && session == captured && logStream == owned) {
                delay(5_000)
                val failure = logError
                if (failure != null && ConnectionRecovery.canRetry(failure)) owned = start(false)
            }
        } finally {
            if (logStream == owned) { logStream = 0; withContext(NonCancellable) { try { backend.call("StopLogs") } catch (_: Exception) {} } }
        }
    }

    fun signIn(development: Boolean = false) {
        if (loginPending || AuthSessionService.running.value) return
        loginPending = true
        task {
            try {
                val app = getApplication<WendyApplication>()
                ContextCompat.startForegroundService(app, Intent(app, AuthSessionService::class.java))
                // Do not open the browser until Android grants foreground service network access.
                withTimeout(5_000) { AuthSessionService.running.first { it } }
                backend.call("Login", development)
                updateEventReader()
            } catch (e: Exception) {
                loginPending = false
                AuthSessionService.cancelLogin()
                throw e
            }
        }
    }
    fun cancelLogin() { browserURL = null; AuthSessionService.cancelLogin() }
    private val foregroundGrace by lazy { ForegroundGrace(viewModelScope, ::applyForeground) }
    fun setForeground(active: Boolean, graceMillis: Long = 0) {
        getApplication<WendyApplication>().visible = active
        foregroundGrace.update(active, graceMillis)
    }
    private fun applyForeground(active: Boolean) {
        if (active && inForeground && mobileReady) return
        inForeground = active
        invalidateInventory()
        if (!initialized) return
        updateEventReader()
        lifecycleJob?.cancel()
        maintainJob?.cancel()
        if (active) activate() else {
            invalidateConnection()
            lifecycleJob = viewModelScope.launch { try { setMobileState(false, account, organization); backend.call("NearbyClose", 0) } catch (e: CancellationException) { throw e } catch (e: Exception) { error = e.message } }
        }
    }
    private fun activate() {
        val previous = lifecycleJob
        foregroundGeneration++
        lifecycleJob = viewModelScope.launch {
            previous?.join()
            try {
                if (!refreshAccounts()) return@launch

                launch { refresh() }
                selected?.let { connect(it) }
                updateEventReader()
            } catch (e: CancellationException) { throw e }
            catch (e: Exception) { error = e.message }
        }
        maintainJob = viewModelScope.launch { maintainExperience() }
    }
    /** Keeps the selected device and lists current while visible (iOS maintainExperience). */
    private suspend fun maintainExperience() {
        var failures = 0
        var lastDiscovery = 0L
        while (currentCoroutineContext().isActive && inForeground) {
            delay(if (failures == 0) 15_000L else minOf(30_000L, 1000L shl minOf(failures, 5)))
            val device = selected
            val failure = detailError
            if (device != null && !connecting && failure != null && ConnectionRecovery.canRetry(failure)) {
                retryConnection()
                failures++
            } else if (session != 0L) {
                failures = 0
                val captured = session
                refreshDetails()
                val appError = appsError; val cameraError = camerasError
                if (session == captured && device != null && appError != null && cameraError != null && ConnectionRecovery.canRetry(appError) && ConnectionRecovery.canRetry(cameraError)) {
                    session = 0; connect(device)
                }
            } else failures = 0
            if (System.currentTimeMillis() - lastDiscovery >= 30_000) { refresh(); lastDiscovery = System.currentTimeMillis() }
        }
    }
    private fun updateEventReader() {
        if (!initialized || (!inForeground && !loginPending)) {
            eventJob?.cancel()
        } else if (eventJob?.isActive != true) {
            val previous = eventJob
            eventJob = viewModelScope.launch {
                previous?.join()
                val transport = PreviewTransport(backend::call)
                while (isActive && (inForeground || loginPending)) {
                    try {
                        transport.hostEvents().collect(::receive)
                        break
                    } catch (e: CancellationException) {
                        throw e
                    } catch (e: Exception) {
                        error = e.message
                        delay(1_000)
                    }
                }
            }
        }
    }

    private suspend fun receive(event: HostEvent) {
        when (event) {
            is HostEvent.OpenBrowser -> if (loginPending) browserURL = event.url
            HostEvent.AccountChanged -> {
                invalidateInventory()
                if (refreshAccounts()) refresh()
            }
            is HostEvent.SignedIn -> {
                try {
                    completeSignIn(event.payload)
                } finally {
                    loginPending = false
                    AuthSessionService.complete()
                    updateEventReader()
                }
            }
            is HostEvent.SignInFailed -> {
                loginPending = false
                error = event.message
                AuthSessionService.complete()
                updateEventReader()
            }
            is HostEvent.Log -> if (event.session == session && event.stream == logStream) {
                logs = (logs + LogEntry.parse(nextID(), event.entry)).takeLast(2000)
            }
            is HostEvent.LogFailed -> if (event.session == session && event.stream == logStream) logError = event.message
            is HostEvent.Failure -> error = event.message
            is HostEvent.Camera -> if (event.session == session) {
                cameraEvents[event.stream] = event.payload
                videoConsumers[event.stream]?.invoke(event.payload)
            }
        }
    }
    override fun onCleared() {
        mobileRuntime.release(runtimeOwner, account, organization)
        AuthSessionService.cancelLogin()
        super.onCleared()
    }
}

data class FleetDevice(val id: String, val name: String, val selector: String, val siteID: String, val site: String, val hardware: String, val address: String, val online: Boolean, val lite: Boolean = false) {
    val siteKey get() = siteID.ifEmpty { site }
    val device get() = Device(selector, name, selector, "Cloud", lite)
}
