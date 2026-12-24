@_spiOnly import CWendyHost
import Foundation

/// Device OS release checks, installation and read-only progress observation.
public extension HostSession {
    /// Requests a device restart to activate an installed update. Check
    /// ``OSUpdateSnapshot/canRestart`` first, then reconnect and verify the persisted outcome.
    func restartAfterOSUpdate(session: UInt64) async throws {
        try await perform { try Self.finish(WDOSRestart(session)) }
    }

    /// Checks the release available for this device without requesting an install.
    func checkOSRelease(session: UInt64) async throws -> OSReleaseSnapshot {
        try await perform {
            guard let result = WDOSRelease(session) else { throw WendyError(message: "Missing OS release information.") }
            defer { WDOSUpdateFree(result) }
            try Self.check(result.pointee.status)
            return try JSONDecoder().decode(OSReleaseSnapshot.self, from: Data(Self.string(result.pointee.json).utf8))
        }
    }

    /// Read current device status without requesting or retrying an installation.
    func osUpdate(session: UInt64) async throws -> OSUpdateSnapshot {
        try await requestOSUpdate(session: session, artifact: "", start: false)
    }

    /// Starts one user-authorized installation from an HTTP or HTTPS artifact URL. Observe the
    /// returned operation to track progress. If the request is interrupted, read status before
    /// retrying.
    func startOSUpdate(session: UInt64, artifact: String) async throws -> OSUpdateSnapshot {
        try await requestOSUpdate(session: session, artifact: artifact, start: true)
    }

    /// Creates a main-actor observer for this connection. Start it with
    /// ``OSUpdateObservation/observe(initial:onChange:)``. After reconnecting, read
    /// ``osUpdate(session:)`` for the persisted result.
    @MainActor
    func observeOSUpdate(session: UInt64, operationID: UUID? = nil) -> OSUpdateObservation {
        OSUpdateObservation(operationID: operationID) { try await self.osUpdate(session: session) }
    }

    /// Reserve the preflight cancellation slot before requesting iOS runtime.
    @_spi(Bridge) func prepareOSUpdate(session: UInt64) { WDOSUpdatePrepare(session) }

    /// Interrupt the local installation RPC, including a queued preflight.
    /// This does not establish whether the remote updater stopped.
    @_spi(Bridge) func interruptOSUpdateRPC(session: UInt64) { WDOSUpdateCancel(session) }

    private func requestOSUpdate(session: UInt64, artifact: String, start: Bool) async throws -> OSUpdateSnapshot {
        try await perform {
            try Self.withCString(artifact) { artifact in
                guard let result = WDOSUpdate(session, artifact, start ? 1 : 0) else { throw WendyError(message: "Missing OS update status.") }
                defer { WDOSUpdateFree(result) }
                try Self.check(result.pointee.status)
                return try JSONDecoder().decode(OSUpdateSnapshot.self, from: Data(Self.string(result.pointee.json).utf8))
            }
        }
    }
}
