package example.orchard

import android.content.Context
import android.content.Intent
import android.net.Uri
import androidx.activity.ComponentActivity
import androidx.activity.compose.LocalActivity
import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.activity.result.contract.ActivityResultContracts.StartActivityForResult
import androidx.activity.viewModels
import androidx.browser.auth.AuthTabIntent
import androidx.compose.material3.Button
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Text
import androidx.compose.runtime.*
import androidx.lifecycle.ViewModel
import androidx.lifecycle.viewModelScope
import dev.wendy.kit.WendyClient
import dev.wendy.kit.AccountSettings
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.Job
import kotlinx.coroutines.NonCancellable
import kotlinx.coroutines.delay
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import java.util.UUID

fun orchardAccount(context: Context): WendyClient? = with(context) {
    if (getString(R.string.callback_host).isBlank()) return null
    val settings = AccountSettings(
        authBase = getString(R.string.orchard_auth_base),
        clientId = getString(R.string.orchard_client_id),
        identityEndpoint = getString(R.string.orchard_identity_endpoint),
        identityResource = getString(R.string.orchard_identity_resource),
        cloudResource = getString(R.string.orchard_cloud_resource),
        cloudGrpc = getString(R.string.orchard_cloud_grpc),
        relayIssuer = getString(R.string.orchard_relay_issuer),
    )
    WendyClient.persistent(applicationContext, settings, "orchard")
}

// Retain the PKCE attempt through rotation. A fresh process never reconstructs
// an attempt from saved state or an incoming URI. Users can start again.
abstract class BrowserHostActivity : ComponentActivity() {
    internal val login by viewModels<BrowserSession>()

    override fun onNewIntent(intent: Intent) {
        super.onNewIntent(intent)
        // Browsers without Auth Tab support use a Custom Tab and an App Link.
        if (intent.action == Intent.ACTION_VIEW) login.appLink(intent.dataString)
    }
}

internal class BrowserSession : ViewModel() {
    class Attempt(val host: String) {
        val id = UUID.randomUUID().toString()
        val redirect = "https://$host/auth/callback"
        val result = CompletableDeferred<String?>()
        var launchUrl by mutableStateOf<String?>(null)
        var state: String? = null
    }

    var active by mutableStateOf<Attempt?>(null)
        private set
    var error by mutableStateOf<String?>(null)
    private var work: Job? = null

    fun start(account: WendyClient, host: String, email: String) {
        if (active != null) return
        val attempt = Attempt(host)
        active = attempt
        work = viewModelScope.launch {
            var pending = false
            try {
                val url = account.begin(email, attempt.redirect)
                pending = true
                attempt.state = requireNotNull(loginState(url))
                attempt.launchUrl = url
                val callback = attempt.result.await()
                if (callback != null) {
                    account.complete(callback)
                    pending = false
                }
            } catch (e: CancellationException) {
                throw e
            } catch (_: Exception) {
                error = "Unable to sign in. Please try again."
            } finally {
                if (pending) withContext(NonCancellable) {
                    runCatching { account.cancelLogin() }
                }
                active = null
            }
        }
    }

    fun cancel() { work?.cancel() }

    fun appLink(callback: String?) {
        val a = active ?: return
        if (validCallback(a.redirect, a.state, callback)) a.result.complete(callback)
    }

    fun authResult(a: Attempt, code: Int, callback: String?) {
        if (a !== active || a.result.isCompleted) return
        when {
            code == AuthTabIntent.RESULT_OK && validCallback(a.redirect, a.state, callback) ->
                a.result.complete(callback)
            code == AuthTabIntent.RESULT_CANCELED -> viewModelScope.launch {
                // Custom Tabs may deliver cancellation and a separate App Link
                // during the same foreground transition. First delivery wins.
                delay(500)
                a.result.complete(null)
            }
            else -> {
                error = "Browser sign-in could not be verified."
                a.result.complete(null)
            }
        }
    }
}

@Composable
fun BrowserLogin(account: WendyClient, onError: (String) -> Unit) {
    val host = LocalActivity.current as BrowserHostActivity
    val login = host.login
    var email by remember { mutableStateOf("") }
    val attempt = login.active
    login.error?.let { message -> LaunchedEffect(message) { onError(message); login.error = null } }
    if (attempt == null) {
        OutlinedTextField(email, { email = it }, label = { Text("Email") }, singleLine = true)
        Button(onClick = { login.start(account, host.getString(R.string.callback_host), email.trim()) }) {
            Text("Sign in with browser")
        }
    } else key(attempt.id) {
        val launcher = rememberLauncherForActivityResult(StartActivityForResult()) { result ->
            login.authResult(attempt, result.resultCode, result.data?.dataString)
        }
        attempt.launchUrl?.let { url ->
            LaunchedEffect(url) {
                attempt.launchUrl = null
                try {
                    AuthTabIntent.Builder().build().launch(
                        launcher, Uri.parse(url), attempt.host, "/auth/callback"
                    )
                } catch (_: Exception) {
                    login.error = "No sign-in browser available."
                    login.cancel()
                }
            }
        }
        Button(onClick = { login.cancel() }) { Text("Cancel sign-in") }
    }
}
