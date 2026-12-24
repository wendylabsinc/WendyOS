package dev.wendy.kit

import android.content.Context
import org.json.JSONObject
import java.io.Closeable
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.getAndUpdate
import kotlinx.coroutines.flow.map
import kotlinx.coroutines.flow.update
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock

/**
 * Public configuration for one trusted deployment and registered OAuth client.
 * Use build configuration or another trusted source. Never take these fields from
 * the sign-in callback. HTTPS URLs must omit credentials, queries and fragments.
 *
 * @property authBase HTTPS origin of the sign-in service, without a trailing slash.
 * @property clientId Registered public client identifier for this application.
 * @property identityResource HTTPS audience for requesting an operator certificate.
 * @property identityEndpoint HTTPS certificate service URL ending in `/v1/identity/certificate`.
 * @property cloudResource HTTPS audience for Cloud API access.
 * @property cloudGrpc Cloud service authority in `host:443` form, without a scheme.
 * @property relayIssuer HTTPS origin trusted to issue relay grants, without a trailing slash.
 */
data class AccountSettings(
    val authBase: String,
    val clientId: String,
    val identityResource: String,
    val identityEndpoint: String,
    val cloudResource: String,
    val cloudGrpc: String,
    val relayIssuer: String,
) {
    internal fun encode(): JSONObject = JSONObject()
        .put("auth_base", authBase)
        .put("client_id", clientId)
        .put("identity_resource", identityResource)
        .put("identity_endpoint", identityEndpoint)
        .put("cloud_resource", cloudResource)
        .put("cloud_grpc", cloudGrpc)
        .put("relay_issuer", relayIssuer)
}

/**
 * Identity at the time of sign-in or restore. Optional text fields use an empty
 * string when unavailable. Use identifiers for selection and names for display.
 */
class Profile internal constructor(row: JSONObject) {
    /** Nonfatal sign-in warning, such as failure to save credentials. Show it when present. */
    val profileWarning: String? = row.optString("profileWarning").takeIf { it.isNotBlank() }
    /** Cloud tenant ID to use with this login. */
    val tenant: String = row.getString("tenant")
    /** Email address reported by the identity provider. */
    val email: String = row.optString("email")
    /** Display name reported by the identity provider. */
    val name: String = row.optString("name")
    /** Subject identifier within [issuer]. */
    val subject: String = row.optString("subject")
    /** Operator identity URI from the issued certificate. */
    val principal: String = row.optString("principal")
    /** Identity provider URL that authenticated this user. */
    val issuer: String = row.optString("issuer")
    /** RFC 3339 access token expiry at capture time. WendyClient operations handle renewal. */
    val expires: String = row.optString("expires")
    /** Display name for [tenant]. */
    val organization: String = row.optString("organization")
}

/** Current local state of an [WendyClient]. Connectivity is independent of this state. */
sealed interface AccountState {
    /** Initial state, also used after logout or when credentials require interactive sign-in. */
    data object SignedOut : AccountState
    /** The last successful sign-in or restore. [profile] is the identity for this session. */
    data class SignedIn(val profile: Profile) : AccountState
    /** Terminal state. Create another account before making further requests. */
    data object Closed : AccountState
}

/**
 * Owns one Wendy login. Keep this object in a ViewModel or another owner that
 * survives browser navigation. Close its devices before changing identity.
 *
 * Suspending operations dispatch native work off the caller thread and throw
 * [WendyException] on service failures. Let coroutine cancellation propagate.
 * Cancellation stops pending work but cannot undo a completed server or storage change.
 *
 * A persistent account starts signed out. Try [restore] before presenting a browser.
 *
 * ```kotlin
 * WendyClient.persistent(context, settings, "primary").use { account ->
 *     account.restore()
 *     val devices = account.assets(onlineOnly = true)
 *     // Present the devices while this account remains open.
 * }
 * ```
 *
 * Use [signOut] to forget credentials. [close] only ends this instance's lifetime.
 *
 * @param settings Trusted deployment and registered browser client.
 * @param store App-managed storage for one login. Omit for an in-memory session
 * or use [persistent] for Android Keystore storage. Construction reads no login.
 * @throws WendyException with [Failure.INVALID] for invalid deployment settings.
 */
class WendyClient @JvmOverloads constructor(
    settings: AccountSettings,
    store: CredentialStore? = null,
) : Closeable {
    /** Factories for accounts with protected storage. */
    companion object {
        /**
         * Uses an Android Keystore key to encrypt the login in application storage
         * excluded from backup. Only the application context is retained.
         *
         * Give each user a stable, distinct [slot] within [settings]. Keep just one
         * account open per slot to avoid conflicting credential updates.
         *
         * @throws IllegalArgumentException if [slot] is blank.
         * @throws WendyException with [Failure.INVALID] for invalid settings.
         */
        fun persistent(context: Context, settings: AccountSettings, slot: String): WendyClient =
            WendyClient(settings, AndroidCredentialStore(context.applicationContext, settings, slot))
    }

    private val access = store as? UnlockStore
    private val handle = Bridge.create(settings, store)
    private val transitions = Mutex()
    private val current = MutableStateFlow<AccountState>(AccountState.SignedOut)
    private var attempt: String? = null

    /**
     * Latest login state. During [complete] and [restore] this is signed out
     * until a new profile is delivered, including when the request is cancelled.
     * Collect in a lifecycle-bound scope. [AccountState.Closed] remains readable
     * after [close] and does not complete the flow.
     */
    val session: StateFlow<AccountState> = current.asStateFlow()

    /**
     * Creates a shared asset inventory in [scope]. Keep one instance per device picker.
     * Replacing the login reloads the list. Signing out or closing clears it.
     * Set [onlineOnly] to restrict each lookup to devices Cloud reports online.
     */
    fun observeAssets(scope: CoroutineScope, onlineOnly: Boolean = false): Inventory<Asset> =
        Inventory(scope, session.map { it is AccountState.SignedIn }) { assets(onlineOnly) }

    private suspend fun request(op: String, args: JSONObject = JSONObject()): JSONObject {
        if (current.value == AccountState.Closed) throw WendyException(Failure.CLOSED)
        if (access != null && !access.available(browser = op == "begin")) throw WendyException(Failure.CLOSED)
        return Bridge.request(op, handle, args)
    }

    /**
     * Starts one browser login. Pass an empty [email] for the universal sign-in page
     * and the app's registered HTTPS `/auth/callback` URL as [redirect].
     *
     * Open the returned URL in the system browser. Keep the same account until
     * [complete] or [cancelLogin]. Cancelling before delivery releases the
     * attempt so another login can start. Never log the URL or save it in UI state.
     *
     * @throws WendyException for an invalid redirect or another pending attempt.
     */
    suspend fun begin(email: String, redirect: String): String = transitions.withLock {
        val args = JSONObject().put("email", email).put("redirect", redirect)
        if (access != null && !access.available()) args.put("unlockAfterRedirect", true)
        val reply = request("begin", args)
        attempt = reply.getString("attempt")
        reply.getString("url")
    }

    /**
     * Finishes [begin] with the complete verified app link, including its query.
     * The callback contains sensitive data. Pass it unchanged and never log it.
     * A rejected callback consumes the attempt. Start again with [begin].
     *
     * @return The signed-in profile. Check [Profile.profileWarning] before continuing.
     */
    suspend fun complete(callback: String): Profile = transitions.withLock {
        val pending = attempt ?: throw WendyException(Failure.INVALID)
        current.changeIdentity {
            request("complete", JSONObject().put("attempt", pending).put("callback", callback))
        }.also { attempt = null }
    }

    /**
     * Discards the pending attempt after browser dismissal. Existing sessions
     * remain usable. To stop a running network request, cancel its coroutine.
     */
    suspend fun cancelLogin() {
        transitions.withLock {
            val pending = attempt ?: return
            request("cancelLogin", JSONObject().put("attempt", pending))
            attempt = null
        }
    }

    /**
     * Restores a saved login and renews credentials if needed.
     * @throws WendyException with [Failure.SIGN_IN] when the user needs to sign in.
     * For [Failure.STORAGE] or [Failure.DISCONNECTED], offer a retry instead.
     */
    suspend fun restore(): Profile = transitions.withLock {
        current.changeIdentity { request("restore") }.also { attempt = null }
    }

    private suspend fun authenticated(op: String, args: JSONObject): JSONObject =
        current.authenticated { request(op, args) }

    /**
     * Fetches one snapshot of accessible Cloud devices. Set [onlineOnly] for
     * devices reported online. For a shared list with refresh, use [observeAssets].
     */
    suspend fun assets(onlineOnly: Boolean = false): List<Asset> {
        val rows = authenticated("assets", JSONObject().put("onlineOnly", onlineOnly))
            .optJSONArray("assets") ?: return emptyList()
        return List(rows.length()) { i ->
            val row = rows.getJSONObject(i)
            Asset(row.getString("id"), row.getString("name"))
        }
    }

    /**
     * Refreshes this login if necessary and opens a verified connection to [asset],
     * the [Asset.id] returned by [assets]. The caller owns the returned [Device].
     *
     * @throws WendyException with [Failure.CLOSED] if the session changed while dialing.
     */
    suspend fun connect(asset: String): Device {
        val handle = authenticated("connectAccount", JSONObject().put("asset", asset)).getLong("handle")
        return Device(handle, access).also { access?.track(it) }
    }

    /** Connects by [Asset.id] using the active login. Close the returned [Device] when finished. */
    suspend fun connect(asset: Asset): Device = connect(asset.id)

    private fun clearSession() {
        current.update { if (it == AccountState.Closed) it else AccountState.SignedOut }
    }

    /**
     * Clears the active login, attempts revocation and removes saved credentials.
     * Close devices first. Local state becomes signed out even if removal fails.
     * @throws WendyException with [Failure.STORAGE] if credentials may remain on disk.
     */
    suspend fun signOut() {
        transitions.withLock {
            clearSession()
            request("signOut")
            attempt = null
        }
    }

    /**
     * Cancels outstanding account requests and releases local resources. Safe to
     * repeat. Saved credentials remain. Devices have separate lifetimes unless
     * this account came from [ProtectedAccount], which closes them on lock.
     */
    override fun close() {
        if (current.getAndUpdate { AccountState.Closed } != AccountState.Closed) {
            access?.close()
            Bridge.close(handle)
        }
    }
}

// Retire the old owner before Go can replace its credentials. A dropped or
// malformed reply leaves the account signed out until identity is known.
@JvmSynthetic
internal suspend fun MutableStateFlow<AccountState>.changeIdentity(request: suspend () -> JSONObject): Profile {
    update { if (it == AccountState.Closed) throw WendyException(Failure.CLOSED) else AccountState.SignedOut }
    val profile = Profile(request().getJSONObject("profile"))
    if (!compareAndSet(AccountState.SignedOut, AccountState.SignedIn(profile))) throw WendyException(Failure.CLOSED)
    return profile
}

@JvmSynthetic
internal suspend fun MutableStateFlow<AccountState>.authenticated(request: suspend () -> JSONObject): JSONObject {
    val owner = value
    if (owner == AccountState.SignedOut) throw WendyException(Failure.SIGN_IN)
    if (owner == AccountState.Closed) throw WendyException(Failure.CLOSED)
    val reply = try {
        request()
    } catch (error: WendyException) {
        throw failureFor(owner, error)
    }
    if (owner !== value) {
        if (reply.has("handle")) Bridge.close(reply.getLong("handle"))
        throw WendyException(Failure.CLOSED)
    }
    return reply
}

// Apply a failure to the login that launched the request. A retired request
// must never prompt a new owner to authenticate or clear its inventory.
@JvmSynthetic
internal fun MutableStateFlow<AccountState>.failureFor(
    owner: AccountState,
    error: WendyException,
): WendyException {
    if (owner !== value || owner == AccountState.Closed) return WendyException(Failure.CLOSED)
    if (error.reason == Failure.SIGN_IN && !compareAndSet(owner, AccountState.SignedOut)) {
        return WendyException(Failure.CLOSED)
    }
    return error
}
