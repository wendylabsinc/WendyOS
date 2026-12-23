package dev.wendy.camera

import kotlinx.coroutines.ExperimentalCoroutinesApi
import kotlinx.coroutines.NonCancellable
import kotlinx.coroutines.awaitCancellation
import kotlinx.coroutines.cancel
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.collect
import kotlinx.coroutines.flow.map
import kotlinx.coroutines.launch
import kotlinx.coroutines.test.runCurrent
import kotlinx.coroutines.test.runTest
import kotlinx.coroutines.withContext
import org.junit.Assert.assertEquals
import org.junit.Test

@OptIn(ExperimentalCoroutinesApi::class)
class InventoryTest {
    @Test fun subscribersShareOneLookupAndRefreshOnReturn() = runTest {
        var requests = 0
        val inventory = Inventory(backgroundScope, MutableStateFlow(true)) { listOf(++requests) }
        runCurrent()
        assertEquals(0, requests)
        val one = backgroundScope.launch { inventory.state.collect() }
        runCurrent()
        val two = backgroundScope.launch { inventory.state.collect() }
        runCurrent()
        one.cancel()
        runCurrent()
        assertEquals(InventoryState.Ready(listOf(1)), inventory.state.value)
        two.cancel()
        runCurrent()
        assertEquals(InventoryState.Inactive, inventory.state.value)
        backgroundScope.launch { inventory.state.collect() }
        runCurrent()
        assertEquals(InventoryState.Ready(listOf(2)), inventory.state.value)
        backgroundScope.cancel()
        runCurrent()
        assertEquals(InventoryState.Inactive, inventory.state.value)
    }

    @Test fun newLoginDropsRowsAndRejectsLateResponseFromOldOwner() = runTest {
        val login = MutableStateFlow<String?>(null)
        val values = mutableListOf<InventoryState<String>>()
        val inventory = Inventory(backgroundScope, login.map { it != null }) {
            val owner = checkNotNull(login.value)
            if (owner == "A") withContext(NonCancellable) { delay(10) }
            listOf(owner)
        }
        backgroundScope.launch { inventory.state.collect(values::add) }
        runCurrent()
        login.value = "A"
        runCurrent()
        assertEquals(InventoryState.Loading, inventory.state.value)
        login.value = "B"
        testScheduler.advanceTimeBy(11)
        runCurrent()
        assertEquals(listOf(InventoryState.Ready(listOf("B"))), values.filterIsInstance<InventoryState.Ready<String>>())
        login.value = null
        runCurrent()
        assertEquals(InventoryState.Inactive, inventory.state.value)
    }

    @Test fun refreshCancelsPendingWorkAndRetriesTypedFailures() = runTest {
        var reads = 0
        var cancelled = 0
        val inventory = Inventory(backgroundScope, MutableStateFlow(true)) {
            when (++reads) {
                1 -> try { awaitCancellation() } finally { cancelled++ }
                2 -> throw CameraException(Failure.DISCONNECTED)
                else -> emptyList<Camera>()
            }
        }
        backgroundScope.launch { inventory.state.collect() }
        runCurrent()
        inventory.refresh()
        runCurrent()
        assertEquals(1, cancelled)
        assertEquals(InventoryState.Failed(Failure.DISCONNECTED), inventory.state.value)
        inventory.refresh()
        runCurrent()
        assertEquals(InventoryState.Ready(emptyList<Camera>()), inventory.state.value)
    }
}
