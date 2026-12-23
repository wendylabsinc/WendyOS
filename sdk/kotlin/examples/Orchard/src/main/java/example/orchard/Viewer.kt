package example.orchard

import android.app.Application
import android.content.ContentResolver
import android.net.Uri
import android.os.Bundle
import androidx.activity.compose.BackHandler
import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.activity.compose.setContent
import androidx.activity.result.contract.ActivityResultContracts.OpenDocument
import androidx.activity.viewModels
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.unit.dp
import androidx.lifecycle.AndroidViewModel
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import androidx.lifecycle.viewModelScope
import dev.wendy.camera.*
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.awaitCancellation
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext

class Viewer : BrowserHostActivity() {
    private val model by viewModels<OrchardModel>()

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        setContent {
            MaterialTheme {
                Surface(Modifier.fillMaxSize()) { Orchard(model, login.active != null) }
            }
        }
    }
}

// Keep one account through browser redirects and rotation. Process restart restores
// credentials from the Keystore-backed slot, never from an Activity's saved state.
internal class OrchardModel(app: Application) : AndroidViewModel(app) {
    var message by mutableStateOf("")
    val account = try {
        orchardAccount(app)
    } catch (_: CameraException) {
        message = "Check the browser sign-in configuration."
        null
    }
    val assets = account?.observeAssets(viewModelScope, onlineOnly = true)
    var busy by mutableStateOf(false)
        private set
    enum class Action { RESTORE, SIGN_OUT }
    var retry by mutableStateOf<Action?>(null)
        private set

    init { updateAccount(Action.RESTORE) }

    fun updateAccount(action: Action) {
        val owner = account ?: return
        if (busy) return
        busy = true
        retry = null
        message = ""
        viewModelScope.launch {
            try {
                when (action) {
                    Action.RESTORE -> owner.restore()
                    Action.SIGN_OUT -> owner.signOut()
                }
            } catch (error: CameraException) {
                if (error.reason != Failure.SIGN_IN) {
                    retry = action
                    message = error.reason.message()
                }
            } finally {
                busy = false
            }
        }
    }

    override fun onCleared() { account?.close() }
}

@Composable
private fun Orchard(model: OrchardModel, signingIn: Boolean) {
    val account = model.account
    val session = account?.session?.collectAsStateWithLifecycle()?.value
    val retry = model.retry
    Column(
        Modifier.safeDrawingPadding().verticalScroll(rememberScrollState()).padding(24.dp),
        verticalArrangement = Arrangement.spacedBy(16.dp),
    ) {
        Text("Orchard", style = MaterialTheme.typography.headlineLarge)
        when {
            model.busy -> LinearProgressIndicator(Modifier.fillMaxWidth())
            retry != null -> Button(onClick = { model.updateAccount(retry) }) {
                Text(if (retry == OrchardModel.Action.SIGN_OUT) "Retry sign out" else "Retry restore")
            }
            session is AccountState.SignedIn -> key(session.profile) {
                val profile = session.profile
                LaunchedEffect(profile) { model.message = "" }
                Text(profile.email.ifBlank { profile.name })
                profile.profileWarning?.let { Text(it, color = MaterialTheme.colorScheme.error) }
                var asset by remember { mutableStateOf<Asset?>(null) }
                val target = asset
                if (target == null) {
                    InventoryList(requireNotNull(model.assets), "No online devices.") { devices ->
                        devices.forEach { device ->
                            OutlinedButton(onClick = { model.message = ""; asset = device }) {
                                Text(device.name.ifBlank { device.id })
                            }
                        }
                    }
                    TextButton(onClick = model.assets::refresh) { Text("Refresh devices") }
                    TextButton(onClick = { model.updateAccount(OrchardModel.Action.SIGN_OUT) }) {
                        Text("Sign out")
                    }
                } else {
                    Text(target.name.ifBlank { target.id })
                    Cameras(connect = { requireNotNull(account).connect(target) }) {
                        asset = null
                        model.message = it
                    }
                }
            }
            else -> {
                if (account != null) BrowserLogin(account) { model.message = it }
                if (!signingIn) ExportedLogin(model)
            }
        }
        if (model.message.isNotEmpty()) Text(model.message, color = MaterialTheme.colorScheme.error)
    }
}

@Composable
private fun ExportedLogin(model: OrchardModel) {
    var tenant by rememberSaveable { mutableStateOf("") }
    var asset by rememberSaveable { mutableStateOf("") }
    var login by remember { mutableStateOf<Uri?>(null) }
    val resolver = LocalContext.current.contentResolver
    val picker = rememberLauncherForActivityResult(OpenDocument()) { uri ->
        login = uri?.takeIf { it.scheme == "content" }
    }
    val uri = login
    if (uri == null) {
        Text("Connect to a device with a Wendy login file.")
        OutlinedTextField(tenant, { tenant = it }, Modifier.fillMaxWidth(), label = { Text("Tenant ID") }, singleLine = true)
        OutlinedTextField(asset, { asset = it }, Modifier.fillMaxWidth(), label = { Text("Asset ID") }, singleLine = true)
        Button(
            enabled = tenant.isNotBlank() && asset.isNotBlank(),
            onClick = { model.message = ""; picker.launch(arrayOf("application/json")) },
        ) { Text("Open exported login") }
    } else {
        Cameras(connect = {
            val bytes = withContext(Dispatchers.IO) { resolver.readLogin(uri) }
            try { Device.connect(tenant.trim(), asset.trim(), bytes) } finally { bytes.fill(0) }
        }) {
            login = null
            model.message = it
        }
    }
}

private fun ContentResolver.readLogin(uri: Uri): ByteArray =
    requireNotNull(openInputStream(uri)).use { stream ->
        // Limit the input even when the document provider reports an unknown length.
        val out = java.io.ByteArrayOutputStream()
        val chunk = ByteArray(8192)
        while (true) {
            val size = stream.read(chunk)
            if (size < 0) break
            require(out.size() + size <= 1024 * 1024)
            out.write(chunk, 0, size)
        }
        out.toByteArray()
    }

@Composable
private fun <T> InventoryList(inventory: Inventory<T>, empty: String, items: @Composable (List<T>) -> Unit) {
    val state by inventory.state.collectAsStateWithLifecycle()
    when (val snapshot = state) {
        InventoryState.Inactive, InventoryState.Loading -> LinearProgressIndicator(Modifier.fillMaxWidth())
        is InventoryState.Failed -> {
            Text(snapshot.reason.message(), color = MaterialTheme.colorScheme.error)
            TextButton(onClick = inventory::refresh) { Text("Retry") }
        }
        is InventoryState.Ready -> if (snapshot.items.isEmpty()) Text(empty) else items(snapshot.items)
    }
}

@Composable
private fun Cameras(connect: suspend () -> Device, disconnect: (String) -> Unit) {
    var viewer by remember { mutableStateOf<Pair<Device, Inventory<Camera>>?>(null) }
    var selection by remember { mutableStateOf<String?>(null) }
    BackHandler { disconnect("") }
    LaunchedEffect(Unit) {
        try {
            connect().use { device ->
                viewer = device to device.observeCameras(this)
                awaitCancellation()
            }
        } catch (cancelled: CancellationException) {
            throw cancelled
        } catch (error: CameraException) {
            disconnect(error.reason.message())
        } catch (_: Exception) {
            disconnect("Unable to read this login file.")
        }
    }

    val connection = viewer
    if (connection == null) {
        LinearProgressIndicator(Modifier.fillMaxWidth())
    } else {
        val (device, inventory) = connection
        InventoryList(inventory, "No cameras available.") { cameras ->
            val camera = cameras.firstOrNull { it.id == selection } ?: cameras.first()
            var aspect by remember(camera.id) { mutableFloatStateOf(4f / 3f) }
            val state = rememberCameraViewState()
            val playback by state.playback.collectAsStateWithLifecycle()
            CameraView(
                device, camera, Modifier.fillMaxWidth().aspectRatio(aspect),
                onResolution = { width, height -> aspect = width.toFloat() / height },
                state = state,
                reconnectOnStall = true,
            ) { disconnect(it.message()) }
            when (playback.phase) {
                PlaybackPhase.OPENING -> Text("Starting camera…")
                PlaybackPhase.STALLED -> Text("Waiting for a new picture…")
                PlaybackPhase.RECOVERING -> Text("Reconnecting to the camera…")
                else -> Unit
            }
            cameras.forEach { choice ->
                FilterChip(
                    selected = choice == camera,
                    onClick = { selection = choice.id },
                    label = { Text(choice.name.ifBlank { choice.id }) },
                )
            }
        }
        TextButton(onClick = inventory::refresh) { Text("Refresh cameras") }
    }
    OutlinedButton(onClick = { disconnect("") }) { Text(if (connection == null) "Cancel" else "Disconnect") }
}

private fun Failure.message() = when (this) {
    Failure.SIGN_IN -> "Sign in again or export a new login."
    Failure.CAMERA_CREDENTIALS -> "Check the camera credentials on the device."
    Failure.DISCONNECTED, Failure.RESTART -> "Connection lost. Reconnect to continue."
    Failure.STORAGE -> "Could not access saved credentials."
    else -> "Unable to complete the request."
}
