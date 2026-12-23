package dev.wendy.camera

import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.currentCoroutineContext
import kotlinx.coroutines.ensureActive
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.collectLatest
import kotlinx.coroutines.flow.combine
import kotlinx.coroutines.flow.distinctUntilChanged
import kotlinx.coroutines.flow.map
import kotlinx.coroutines.flow.update
import kotlinx.coroutines.launch

/** Latest result of an [Inventory] lookup. */
sealed interface InventoryState<out T> {
    /** No collectors, no valid owner, or the owning scope ended. */
    data object Inactive : InventoryState<Nothing>
    /** A lookup is in progress. Previous rows have been cleared. */
    data object Loading : InventoryState<Nothing>
    /** A successful lookup. [items] may be empty. */
    data class Ready<T>(val items: List<T>) : InventoryState<T>
    /** Lookup failed. Use [reason] to choose a recovery action. */
    data class Failed(val reason: Failure) : InventoryState<Nothing>
}

/**
 * Shared snapshot for one account or device. Keep one instance per list in a caller-owned
 * scope, e.g. viewModelScope, and collect [state] with collectAsStateWithLifecycle.
 * The first collector fetches the list. Losing the last collector cancels the lookup
 * and clears the snapshot. Returning to the screen fetches fresh data. There is no timer.
 */
class Inventory<T> internal constructor(
    scope: CoroutineScope,
    available: Flow<Boolean>,
    read: suspend () -> List<T>,
) {
    private val changes = MutableStateFlow(0L)
    private val snapshot = MutableStateFlow<InventoryState<T>>(InventoryState.Inactive)
    /**
     * Observe the latest snapshot. Reading `state.value` alone starts no work.
     * The scope passed to [Account.observeAssets] or [Device.observeCameras]
     * controls how long this inventory can refresh.
     */
    val state: StateFlow<InventoryState<T>> = snapshot.asStateFlow()

    init {
        scope.launch {
            val observed = snapshot.subscriptionCount.map { it > 0 }.distinctUntilChanged()
            try {
                // A new login can replace an existing one without passing through signed-out.
                // Do not deduplicate availability or carry a previous owner's rows forward.
                combine(observed, available, changes) { visible, ready, _ -> visible && ready }
                    .collectLatest { active ->
                        if (!active) {
                            snapshot.value = InventoryState.Inactive
                            return@collectLatest
                        }
                        snapshot.value = InventoryState.Loading
                        val result = try {
                            InventoryState.Ready(read())
                        } catch (error: CameraException) {
                            InventoryState.Failed(error.reason)
                        }
                        currentCoroutineContext().ensureActive()
                        snapshot.value = result
                    }
            } finally {
                snapshot.value = InventoryState.Inactive
            }
        }
    }

    /**
     * Requests a fresh snapshot while observed. Repeated requests may coalesce.
     * A newer lookup cancels the previous one. No work runs while inactive.
     */
    fun refresh() { changes.update { it + 1 } }
}
