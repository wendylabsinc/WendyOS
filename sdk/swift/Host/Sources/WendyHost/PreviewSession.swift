@_spiOnly import CWendyHost
import Foundation
import Synchronization

/// An independent connection for a single camera stream.
///
/// Create one preview per simultaneous stream. Call ``cameras(selector:requiresMTLS:)`` before
/// using device operations, then consume ``events`` from a single task. Cancelling an in-flight
/// operation retires this preview. Always await ``close()`` when finished, including after
/// cancellation. Account changes can retire all previews.
public final class PreviewSession: Identifiable, Sendable {
    private static let queue = DispatchQueue(label: "dev.wendy.preview", qos: .userInitiated, attributes: .concurrent)
    /// Opaque identifier used as this preview’s stream ID.
    public let id: UInt64
    private let state = Mutex((reading: false, closed: false))

    var isClosed: Bool { state.withLock { $0.closed } }

    func acquireReader() -> Bool {
        state.withLock {
            guard !$0.reading else { return false }
            $0.reading = true
            return true
        }
    }

    func releaseReader() { state.withLock { $0.reading = false } }

    /// Reserves a preview handle. Returns nil while previews are suspended, during account changes
    /// or after shutdown.
    public init?() {
        let handle = WDPreviewCreate()
        guard handle != 0 else { return nil }
        id = handle
    }

    /// Connects to the device or refreshes its camera list. Pass the selector and mutual TLS policy
    /// from the same ``Device``. Changing targets or reconnecting after a lost connection can stop
    /// playback.
    public func cameras(selector: String, requiresMTLS: Bool) async throws -> [HostCamera] {
        try await run { handle in
            try HostSession.withCString(selector) {
                try HostSession.readCameras(WDPreviewCameras(handle, $0, requiresMTLS ? 1 : 0))
            }
        }
    }

    /// Lists apps on this preview’s device without switching the host’s main connection.
    public func apps() async throws -> [DeviceApp] {
        try await run { try HostSession.readApps(WDPreviewApps($0)) }
    }

    /// Only unambiguous pairing identities with nonempty names can label frames.
    public func sensorPairings() async throws -> [String: String] {
        try await run { handle in
            guard let result = WDPreviewSensorPairings(handle) else { throw WendyError(message: "Missing sensor source names.") }
            defer { WDPairingsFree(result) }
            try HostSession.check(result.pointee.status)
            let rows = UnsafeBufferPointer(start: result.pointee.items, count: Int(result.pointee.count))
            let grouped = Dictionary(grouping: rows, by: { HostSession.string($0.id) })
            return grouped.reduce(into: [:]) { names, group in
                guard !group.key.isEmpty, group.value.count == 1, let row = group.value.first else { return }
                let name = HostSession.string(row.name).trimmingCharacters(in: .whitespacesAndNewlines)
                if !name.isEmpty { names[group.key] = name }
            }
        }
    }

    /// Resolves an app’s HTTP endpoint using this preview. Pass the app’s identifier and keep the
    /// preview open while using its URL.
    public func openApp(_ appID: String) async throws -> URL {
        try await run { handle in
            try HostSession.withCString(appID) {
                try HostSession.readAppURL(WDPreviewOpenApp(handle, $0))
            }
        }
    }

    /// Plays a nonempty ``Camera/stableID`` from the latest list. Missing or ambiguous identities
    /// throw ``WendyError``. After a successful play, close this preview and create a new one
    /// before playing again. Each preview’s ``events`` belong to just one stream.
    public func play(_ stableID: String) async throws {
        try await run { handle in
            try HostSession.withCString(stableID) { try HostSession.finish(WDPreviewPlay(handle, $0)) }
        }
    }

    /// Permanently interrupts this preview without waiting for cleanup. Safe to call from a task
    /// cancellation handler. Follow with ``close()``.
    public func cancel() {
        state.withLock { $0.closed = true }
        WDPreviewCancel(id)
    }

    /// Releases the preview and waits for pending native operations off the main actor. May be
    /// called again or from an already cancelled task.
    public func close() async {
        state.withLock { $0.closed = true }
        _ = try? await BlockingWork.run(on: Self.queue, unlessCancelled: false) { [id] in WDPreviewClose(id) }
    }

    deinit {
        // Explicit close joins cleanup. This fallback must not block the UI.
        Self.queue.async { [id] in WDPreviewClose(id) }
    }

    private func run<Value: Sendable>(_ operation: @escaping @Sendable (UInt64) throws -> Value) async throws -> Value {
        try await withTaskCancellationHandler {
            try await BlockingWork.run(on: Self.queue) { [self] in try operation(id) }
        } onCancel: {
            cancel()
        }
    }
}
