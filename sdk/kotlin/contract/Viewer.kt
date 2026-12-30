package example.orchard

import androidx.activity.viewModels
import androidx.lifecycle.ViewModel
import kotlinx.coroutines.delay
import kotlinx.coroutines.withContext
import kotlinx.coroutines.withTimeout
import kotlinx.coroutines.withTimeoutOrNull
import androidx.lifecycle.lifecycleScope
import android.graphics.Bitmap
import android.graphics.Color
import android.os.*
import android.util.Log
import android.view.PixelCopy
import android.view.SurfaceHolder
import java.io.IOException
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit
import dev.wendy.kit.*
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.launch

class TestAccount : ViewModel() {
    val account = WendyClient(AccountSettings(
        "https://auth.example.invalid", "orchard", "https://pki.example.invalid/identity",
        "https://identity.example.invalid/v1/identity/certificate",
        "https://cloud.example.invalid/api", "api.example.invalid:443", "https://api.example.invalid"
    ))
    override fun onCleared() = account.close()
}

class Viewer : BrowserHostActivity() {
    private val holder by viewModels<TestAccount>()

    private lateinit var player: CameraPlayer
    @Volatile private var stream: CameraStream? = null
    @Volatile private var stopped = false

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        player = CameraPlayer(this, { Log.e("Orchard", it) })
        val ready = CountDownLatch(1)
        player.holder.addCallback(object : SurfaceHolder.Callback {
            override fun surfaceCreated(holder: SurfaceHolder) { ready.countDown() }
            override fun surfaceChanged(holder: SurfaceHolder, format: Int, width: Int, height: Int) {}
            override fun surfaceDestroyed(holder: SurfaceHolder) {}
        })
        setContentView(player)
        lifecycleScope.launch(Dispatchers.IO) {
            try {
                check(ready.await(10, TimeUnit.SECONDS)) { "No display surface" }
                if (!withContext(Dispatchers.Main) { verifyBrowser(savedInstanceState != null) }) return@launch
                verifyAccount()
                val login = assets.open("test.h264").use { it.readBytes() }
                verifyReadCancellation(login)
                Device.connect("fixture", "", login).use { device ->
                    val app = device.apps().single()
                    check(app == InstalledApp("sample", "1.0", true))
                    device.stopApp(app)
                    device.startApp(app)
                    Log.i("Orchard", "PASS shared app and camera connection")
                    val cameras = device.cameras()
                    check(cameras.map { it.id } == listOf("front", "loss", "auth"))
                    device.open(cameras.first()).use { feed ->
                        stream = feed
                        if (!stopped) verify(device, feed, login)
                    }
                }
            } catch (e: CancellationException) { throw e }
            catch (e: WendyException) { Log.e("Orchard", e.reason.name) }
            catch (e: Exception) { Log.e("Orchard", "Viewer failed", e) }
        }
    }

    // Exercise real PKCE setup locally, substituting only the external browser.
    private suspend fun verifyBrowser(recreated: Boolean): Boolean = withTimeout(10_000) {
        val account = holder.account
        val host = "orchard.example.invalid"
        if (!recreated) {
            login.start(account, host, "")
            while (login.active?.state == null) {
                check(login.error == null)
                delay(10)
            }
            recreate()
            return@withTimeout false
        }
        val attempt = checkNotNull(login.active)
        val callback = "${attempt.redirect}?state=${attempt.state}&error=access_denied"
        login.appLink("${attempt.redirect}?state=old")
        check(!attempt.result.isCompleted)
        login.authResult(attempt, RESULT_CANCELED, null)
        while (login.active != null) delay(10)
        check(login.error == null)
        // A cold activity cannot accept a callback from the previous process.
        val cold = BrowserSession()
        cold.appLink(callback)
        check(cold.active == null)
        login.start(account, host, "")
        while (login.active?.state == null) {
            check(login.error == null)
            delay(10)
        }
        val replacement = checkNotNull(login.active)
        login.appLink(callback)
        check(!replacement.result.isCompleted)
        login.appLink("${replacement.redirect}?state=${replacement.state}&error=access_denied")
        while (login.active != null) delay(10)
        check(login.error != null)
        // A denial must consume the matching native attempt. A missing or
        // stale attempt ID would leave the next begin blocked.
        account.begin("", attempt.redirect)
        try {
            account.complete(callback)
            error("Unexpected login")
        } catch (failure: WendyException) {
            check(failure.reason == Failure.INVALID)
        }
        account.begin("", attempt.redirect)
        account.cancelLogin()
        account.begin("", attempt.redirect)
        account.cancelLogin()
        Log.i("Orchard", "PASS browser rotation, dismissal, stale callback, fallback denial, restart")
        true
    }

    // No browser or network access is required for the signed-out state.
    private suspend fun verifyAccount() {
        val settings = AccountSettings(
            authBase = "https://auth.example.invalid",
            clientId = "orchard",
            identityResource = "https://pki.example.invalid/identity",
            identityEndpoint = "https://identity.example.invalid/v1/identity/certificate",
            cloudResource = "https://cloud.example.invalid/api",
            cloudGrpc = "api.example.invalid:443",
            relayIssuer = "https://api.example.invalid",
        )
        withContext(Dispatchers.Main) { verifyCredentialStore(settings) }
        WendyClient.persistent(this, settings, "contract").use {
            try { it.restore(); error("unexpected credentials") }
            catch (error: WendyException) { check(error.reason == Failure.SIGN_IN) }
            try { it.assets(); error("unexpected assets") }
            catch (error: WendyException) { check(error.reason == Failure.SIGN_IN) }
            it.signOut()
        }
        val account = WendyClient(settings)
        account.use {
            check(it.session.value == AccountState.SignedOut)
            it.cancelLogin()
            try {
                it.connect("asset").use { error("expected sign-in requirement") }
            } catch (error: WendyException) {
                check(error.reason == Failure.SIGN_IN)
            }
            it.signOut()
        }
        check(account.session.value == AccountState.Closed)
        try {
            account.connect("asset").use { error("expected released account") }
        } catch (error: WendyException) {
            check(error.reason == Failure.CLOSED)
        }
    }

    private suspend fun verifyReadCancellation(data: ByteArray) = withTimeout(5_000) {
        Device.connect("fixture", "blocked", data).use { device ->
            device.open("front").use { first ->
                device.open("front").use { peer ->
                    check(first.next().contentEquals(data))
                    check(withTimeoutOrNull(100) { first.next() } == null)
                    try { first.next(); error("expected closed stream") }
                    catch (e: WendyException) { check(e.reason == Failure.CLOSED) }
                    check(peer.next().contentEquals(data))
                }
            }
        }
    }

    private suspend fun verify(device: Device, feed: CameraStream, data: ByteArray) {
        device.open("front").use { peer ->
            repeat(25) { player.append(feed.next()) }
            feed.close()
            check(peer.next().contentEquals(data))
        }
        for ((id, reason) in listOf("loss" to Failure.DISCONNECTED, "auth" to Failure.SIGN_IN)) {
            device.open(id).use { s ->
                if (id == "loss") s.next()
                try { s.next(); error("expected failure") }
                catch (e: WendyException) { check(e.reason == reason) }
            }
        }
        check(device.video(device.cameras().first { it.id == "front" }).first().contentEquals(data))
        val inventory = device.observeCameras(lifecycleScope)
        val results = kotlinx.coroutines.withTimeout(5_000) {
            inventory.state.first { it is InventoryState.Ready || it is InventoryState.Failed }
        }
        check(results is InventoryState.Ready && results.items.first().id == "front")
        // A cold software decoder may still be draining after the last append.
        player.post { checkDisplay(SystemClock.elapsedRealtime() + 5000) }
    }

    private fun checkDisplay(deadline: Long) {
        if (stopped) return
        val bitmap = Bitmap.createBitmap(640, 480, Bitmap.Config.ARGB_8888)
        PixelCopy.request(player, bitmap, { result ->
            if (result == PixelCopy.ERROR_SOURCE_NO_DATA && SystemClock.elapsedRealtime() < deadline) {
                player.postDelayed({ checkDisplay(deadline) }, 100)
            } else if (result == PixelCopy.SUCCESS && Color.red(bitmap.getPixel(320, 60)) > 200 &&
                Color.blue(bitmap.getPixel(320, 420)) > 200) {
                Log.i("Orchard", "PASS account lifecycle, display, two viewers, disconnect, sign-in, reopen")
            } else Log.e("Orchard", "Render failed ($result)")
        }, Handler(Looper.getMainLooper()))
    }

    override fun onDestroy() {
        stopped = true
        stream?.close()
        player.close()
        super.onDestroy()
    }
}

// This implementation lives in the consuming app. No keep rule or SDK internals
// are needed. It uses only synthetic records and never contacts a service.
private class TestVault : CredentialStore {
    @Volatile var locked = false
    @Volatile var record: ByteArray? = null
    @Volatile var clears = 0
    @Volatile var calledOnMain = false

    private fun requireAccess() {
        if (Looper.myLooper() == Looper.getMainLooper()) calledOnMain = true
        if (locked) throw IOException("Fixture vault locked")
    }

    override fun load(): ByteArray? {
        requireAccess()
        return record?.copyOf()
    }

    override fun save(record: ByteArray) {
        requireAccess()
        this.record = record.copyOf()
    }

    override fun clear() {
        requireAccess()
        record = null
        clears++
    }
}

internal suspend fun verifyCredentialStore(settings: AccountSettings) {
    suspend fun expect(reason: Failure, operation: suspend () -> Unit) {
        try {
            operation()
            error("Expected $reason")
        } catch (error: WendyException) {
            check(error.reason == reason) { "Expected $reason, got ${error.reason}" }
        }
    }
    // No browser, enrolled biometric or device credential is needed to start.
    for (policy in UnlockPolicy.entries) {
        val owner = ProtectedAccount(settings, "fixture", policy)
        repeat(2) {
            try {
                val url = owner.begin("", "https://orchard.example.invalid/auth/callback")
                check(url.startsWith("https://auth.example.invalid/"))
                check(owner.state.value == UnlockState.LOCKED)
            } finally {
                owner.lock()
            }
        }
    }
    Log.i("Orchard", "PASS locked browser start for both policies")
    val vault = TestVault()
    WendyClient(settings, store = vault).use { account ->
        expect(Failure.SIGN_IN) { account.restore() }
        vault.record = byteArrayOf()
        expect(Failure.STORAGE) { account.restore() }
        vault.record = ByteArray((1 shl 20) + 1)
        expect(Failure.STORAGE) { account.restore() }
        vault.record = byteArrayOf(1)
        vault.locked = true
        expect(Failure.STORAGE) { account.restore() }
        expect(Failure.STORAGE) { account.signOut() }
        check(account.session.value == AccountState.SignedOut)
    }
    check(vault.clears == 0 && vault.record != null)
    vault.locked = false
    WendyClient(settings, store = vault).use { account ->
        // Restore and browser login must preserve damage until explicit sign-out.
        expect(Failure.SIGN_IN) { account.restore() }
        expect(Failure.STORAGE) { account.begin("", "https://orchard.example.invalid/auth/callback") }
        check(vault.clears == 0 && vault.record.contentEquals(byteArrayOf(1)))
        account.signOut()
        check(vault.clears == 1 && vault.record == null)
        expect(Failure.SIGN_IN) { account.restore() }
        account.begin("", "https://orchard.example.invalid/auth/callback")
        account.cancelLogin()
        // Never delete a record reserved for another signing policy.
        val foreign = """{"version":3}""".toByteArray()
        vault.record = foreign
        expect(Failure.STORAGE) { account.signOut() }
        check(vault.clears == 1 && vault.record.contentEquals(foreign))
    }
    check(!vault.calledOnMain)
    Log.i("Orchard", "PASS custom credential storage, lock, retry, clear, worker callbacks")
}
