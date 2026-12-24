package dev.wendy.ui

import dev.wendy.kit.*

import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.setValue
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import org.json.JSONObject

internal data class MobileAccounts(
    val account: String = "",
    val organization: String = "",
    val accounts: List<JSONObject> = emptyList(),
    val organizations: List<JSONObject> = emptyList(),
)

/**
 * Owned by the model on the main thread. Refreshes for a single choice are
 * serialized. A new user choice or successful browser login can proceed
 * immediately, without waiting for the old organization's network request.
 */
internal class MobileAccountSelection {
    // A published selection is only a candidate until the runtime accepts it.
    // Discovery must retain this generation through its final UI update.
    var generation = 0L
        private set
    // Runtime activation may finish after inventory is published and produce no other state change.
    var ready by mutableStateOf(false)
        private set

    val activeGeneration: Long? get() = generation.takeIf { ready }

    fun invalidate() {
        generation++
        ready = false
    }

    suspend fun activate(apply: suspend () -> Unit): Boolean {
        if (ready) return true
        val pending = generation
        apply()
        if (generation != pending) return false
        generation++
        ready = true
        return true
    }

    private var requests = Mutex()
    private var login: Pair<String, String>? = null

    fun signedIn(context: String, tenant: String) {
        require(context.isNotBlank() && tenant.isNotBlank())
        requests = Mutex()
        login = context to tenant
    }

    fun chosen() {
        requests = Mutex()
        login = null
    }

    suspend fun refresh(
        current: () -> MobileAccounts,
        loadAccounts: suspend () -> List<JSONObject>,
        loadOrganizations: suspend (String) -> List<JSONObject>,
        publish: (MobileAccounts) -> Unit,
    ): Boolean {
        val owner = requests
        return owner.withLock {
            if (owner !== requests) return@withLock false
            try {
                val accounts = loadAccounts()
                if (owner !== requests) return@withLock false
                val previous = current()
                val preferred = accounts.firstOrNull { it.text("Context") == previous.account }
                val active = accounts.firstOrNull { it.flag("Active") }
                val pending = login
                val saved = if (pending != null) {
                    checkNotNull(accounts.firstOrNull {
                        it.text("Context") == pending.first && it.text("OrganizationID") == pending.second && it.number("State") == 1L
                    }) { "The new sign-in is unavailable. Refresh accounts." }
                } else preferred ?: active ?: accounts.firstOrNull()
                val account = saved?.text("Context").orEmpty()
                val tenant = saved?.takeIf { it.number("State") == 1L }?.text("OrganizationID").orEmpty()
                val prior = previous.accounts.firstOrNull { it.text("Context") == account }
                val keep = pending == null && account.isNotEmpty() && previous.account == account &&
                    (prior == null || prior.text("OrganizationID") == tenant)
                val organization = previous.organization.takeIf { keep && it.isNotEmpty() } ?: tenant
                val local = if (tenant.isEmpty()) null else json(
                    "id" to tenant, "name" to saved?.text("OrganizationName").orEmpty().ifEmpty { tenant },
                )
                val choices = if (keep) previous.organizations else emptyList()
                val snapshot = MobileAccounts(account, organization, accounts, choices.including(local))
                // Make the certificate scope available to the app and Always-on VPN
                // before attempting the optional organization name lookup.
                publish(snapshot)
                login = null
                if (account.isEmpty()) return@withLock true
                val remote = try {
                    loadOrganizations(account)
                } catch (e: CancellationException) {
                    throw e
                } catch (e: Exception) {
                    if (tenant.isEmpty() || organization != tenant) throw e
                    return@withLock owner === requests
                }
                if (owner !== requests) return@withLock false
                val organizations = remote.including(local)
                val selected = organization.takeIf { id -> organizations.any { it.text("id") == id } }
                    ?: tenant.ifEmpty { organizations.firstOrNull()?.text("id").orEmpty() }
                publish(snapshot.copy(organization = selected, organizations = organizations))
                true
            } catch (e: CancellationException) {
                throw e
            } catch (e: Exception) {
                if (owner !== requests) false else throw e
            }
        }
    }

    private fun List<JSONObject>.including(local: JSONObject?): List<JSONObject> =
        if (local == null || any { it.text("id") == local.text("id") }) this else this + local
}
