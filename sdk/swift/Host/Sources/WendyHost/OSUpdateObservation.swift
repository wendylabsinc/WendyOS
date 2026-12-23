import Foundation
import Observation

/// A main-actor view of one installation on one connection.
///
/// Observe the latest snapshot from SwiftUI. Retain this model across navigation or pass the
/// operation ID to a new observer on the same connection. After reconnecting, check the device’s
/// persisted result.
@MainActor @Observable
public final class OSUpdateObservation {
    /// The observer’s lifecycle, independent of the device’s installation outcome.
    public enum State: Sendable, Equatable {
        /// No reader is active, including after cancellation or explicit detachment.
        case detached
        /// A status read or the next refresh is pending.
        case observing
        /// The last matching snapshot reported no active installation.
        case inactive
        /// Reading failed or the installation identity changed.
        case interrupted
    }

    /// A failure to correlate the observed status with the selected installation.
    public enum ObservationError: Error {
        /// The read returned a different operation ID or lost the previously observed one.
        case operationChanged
    }

    /// The last matching status, retained when observation stops.
    public private(set) var snapshot: OSUpdateSnapshot?
    /// The expected connection-local identifier, adopted from the first identified snapshot if
    /// omitted.
    public private(set) var operationID: UUID?
    /// The current observation state.
    public private(set) var state: State = .detached

    private let read: @MainActor () async throws -> OSUpdateSnapshot
    @ObservationIgnored private var generation: UUID?

    /// Creates a detached observer with an optional expected operation ID. The read closure must
    /// fetch status without initiating an installation.
    public init(operationID: UUID? = nil, read: @escaping @MainActor () async throws -> OSUpdateSnapshot) {
        self.operationID = operationID
        self.read = read
    }

    /// Observes status until the operation becomes inactive, observation stops or a read fails.
    ///
    /// Supply the start response as `initial` for a new installation. Otherwise the first read runs
    /// immediately. Active installations refresh every three seconds. The main-actor callback
    /// receives each accepted snapshot. A second call replaces the observer.
    ///
    /// Cancelling the current task stops observation without cancelling the device update. A
    /// changed operation throws ``ObservationError/operationChanged``. Status errors propagate to
    /// the caller.
    public func observe(
        initial: OSUpdateSnapshot? = nil,
        onChange: (OSUpdateSnapshot) -> Void = { _ in }
    ) async throws {
        try Task.checkCancellation()
        let token = UUID()
        generation = token
        state = .observing
        var first = initial
        do {
            while generation == token {
                let next: OSUpdateSnapshot
                if let first { next = first }
                else { next = try await read() }
                first = nil
                try Task.checkCancellation()
                guard generation == token else { return }
                if let operationID, next.install.id != operationID {
                    throw ObservationError.operationChanged
                }
                operationID = next.install.id
                snapshot = next
                onChange(next)
                guard generation == token else { return }
                if !next.install.active {
                    state = .inactive
                    generation = nil
                    return
                }
                try await Task.sleep(for: .seconds(3))
            }
        } catch {
            guard generation == token else { return }
            generation = nil
            state = Task.isCancelled ? .detached : .interrupted
            throw error
        }
    }

    /// Drop pending results immediately. The owner can also cancel the task
    /// awaiting observe() to interrupt the status refresh delay.
    public func stopObserving() {
        generation = nil
        state = .detached
    }
}
