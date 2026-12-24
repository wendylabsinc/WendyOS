package dev.wendy.ui

import dev.wendy.kit.*

import androidx.compose.runtime.derivedStateOf
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.CoroutineStart
import kotlinx.coroutines.async
import kotlinx.coroutines.runBlocking
import org.json.JSONObject
import org.junit.Assert.*
import org.junit.Test

class MobileAccountSelectionTest {
    private val selection = MobileAccountSelection()
    private val old = saved("one", active = true)
    private val active = saved("two", active = false)
    private var state = MobileAccounts("one", "tenant-one")

    private fun saved(name: String, active: Boolean) = json(
        "State" to 1, "Context" to name, "Active" to active, "Email" to "viewer@example.invalid",
        "Cloud" to "https://cloud.example.invalid", "OrganizationID" to "tenant-$name",
        "OrganizationName" to "Team $name",
    )

    private suspend fun refresh(
        accounts: suspend () -> List<JSONObject> = { listOf(old, active) },
        organizations: suspend (String) -> List<JSONObject> = { emptyList() },
    ) = selection.refresh({ state }, accounts, organizations) { state = it }

    @Test fun composeObservesRuntimeRetirementAndReactivationWithoutAnotherInventoryChange() = runBlocking {
        val ready = derivedStateOf { selection.ready }
        assertFalse(ready.value)
        selection.activate {}
        assertTrue(ready.value)
        selection.invalidate()
        assertFalse(ready.value)
        selection.activate {}
        assertTrue(ready.value)
    }

    @Test fun loginSelectsSavedScopeWhileOldDefaultRemainsActive() = runBlocking {
        assertTrue(refresh())
        assertEquals("one", state.account)
        selection.signedIn("two", "tenant-two")
        assertTrue(refresh { account ->
            assertEquals("two", account)
            assertEquals("tenant-two", state.organization)
            assertEquals("Team two", state.organizations.single().text("name"))
            error("Offline")
        })
        assertEquals("two", state.account)
        assertEquals("tenant-two", state.organization)
    }

    @Test fun foregroundRefreshKeepsLoginAndRejectsMismatchedTenant() = runBlocking {
        selection.signedIn("two", "wrong-tenant")
        try {
            refresh()
            fail("Accepted a mismatched tenant")
        } catch (_: IllegalStateException) {
            assertEquals("one", state.account)
        }
        selection.signedIn("two", "tenant-two")
        assertTrue(refresh())
        assertTrue(refresh())
        assertEquals("two", state.account)
        assertEquals("tenant-two", state.organization)
    }

    @Test fun firstRemoteOrganizationCannotOverrideCertificate() = runBlocking {
        selection.signedIn("two", "tenant-two")
        assertTrue(refresh { listOf(json("id" to "other")) })
        assertEquals("tenant-two", state.organization)
        assertEquals(listOf("other", "tenant-two"), state.organizations.map { it.text("id") })
    }

    @Test fun explicitChoiceWinsOverPendingLoginRead() = runBlocking {
        selection.signedIn("two", "tenant-two")
        val pending = CompletableDeferred<List<JSONObject>>()
        val login = async(start = CoroutineStart.UNDISPATCHED) {
            refresh(accounts = { pending.await() })
        }
        selection.chosen()
        assertTrue(refresh())
        pending.complete(listOf(active))
        assertFalse(login.await())
        assertEquals("one", state.account)
        assertEquals("tenant-one", state.organization)
    }

    @Test fun oldOrganizationResultCannotReplaceNewLogin() = runBlocking {
        val pending = CompletableDeferred<List<JSONObject>>()
        val previous = async(start = CoroutineStart.UNDISPATCHED) { refresh { pending.await() } }
        selection.signedIn("two", "tenant-two")
        assertTrue(refresh())
        pending.complete(listOf(json("id" to "old")))
        assertFalse(previous.await())
        assertEquals("tenant-two", state.organization)
        assertEquals("tenant-two", state.organizations.single().text("id"))
    }

    @Test fun refreshedCertificateCannotKeepThePreviousTenantsInventory() = runBlocking {
        assertTrue(refresh())
        val updated = saved("one", true).put("OrganizationID", "new-tenant")
        assertTrue(refresh(accounts = { listOf(updated) }) { error("Offline") })
        assertEquals("new-tenant", state.organization)
        assertEquals("new-tenant", state.organizations.single().text("id"))
    }

    @Test fun failedReadAfterLoginKeepsTheNewSelectionPending() = runBlocking {
        selection.signedIn("two", "tenant-two")
        try {
            refresh(accounts = { error("Locked") })
            fail("Failed account read was ignored")
        } catch (_: IllegalStateException) {
            assertEquals("one", state.account)
        }
        assertTrue(refresh())
        assertEquals("two", state.account)
    }

    @Test fun discoveryCannotReadOldNativeScopeWhileOrganizationsOrActivationArePending() = runBlocking {
        var nativeAccount = "one"
        var displayed: String? = null
        var requests = 0
        suspend fun discover(wait: suspend () -> Unit = {}) {
            val generation = selection.activeGeneration ?: return
            requests++
            val result = nativeAccount
            wait()
            if (generation == selection.activeGeneration) displayed = result
        }

        assertTrue(selection.activate {})
        val firstResponse = CompletableDeferred<Unit>()
        val oldRequest = async(start = CoroutineStart.UNDISPATCHED) { discover { firstResponse.await() } }
        selection.chosen()
        selection.invalidate()
        state = MobileAccounts("two")
        val organizations = CompletableDeferred<List<JSONObject>>()
        val activation = CompletableDeferred<Unit>()
        val switching = async(start = CoroutineStart.UNDISPATCHED) {
            refresh { organizations.await() } && selection.activate {
                activation.await()
                nativeAccount = state.account
            }
        }
        assertEquals("tenant-two", state.organization)
        discover()
        organizations.complete(emptyList())
        kotlinx.coroutines.yield()
        discover()
        assertEquals(1, requests)
        activation.complete(Unit)
        assertTrue(switching.await())
        firstResponse.complete(Unit)
        oldRequest.await()
        assertTrue(runCatching { discover { error("offline") } }.isFailure)
        assertNull(displayed)
        discover()
        assertEquals("two", displayed)
    }

    @Test fun failedAndSupersededActivationsKeepDiscoveryClosed() = runBlocking {
        assertTrue(runCatching { selection.activate { error("unavailable") } }.isFailure)
        assertNull(selection.activeGeneration)
        assertFalse(selection.activate { selection.invalidate() })
        assertNull(selection.activeGeneration)
    }

    @Test fun missingAccountClearsScopeAndSkipsCloudRequest() = runBlocking {
        assertTrue(refresh(accounts = { emptyList() }) { error("Unexpected cloud query") })
        assertEquals(MobileAccounts(), state)
    }
}
