import Foundation
import WendyPlayback
#if WENDY_SDK
internal import CWendyHost
#else
internal import WendyNative
#endif

/// An app installed on a connected device. The ID identifies the app across releases.
public struct InstalledApp: Decodable, Hashable, Identifiable, Sendable {
    /// The app name used by the agent, without a service suffix.
    public let id: String
    /// The deployed version, or an empty string for an unversioned build.
    public let version: String
    /// True if at least one service is running.
    public let isRunning: Bool

    private enum CodingKeys: String, CodingKey {
        case id, version
        case isRunning = "running"
    }
}

/// A failure that an app can use to choose its next action.
///
/// Switch on the case to decide whether to prompt, reconnect, or retry.
/// Swift task cancellation propagates separately as `CancellationError`.
public enum WendyClientError: String, LocalizedError, Sendable {
    /// The Wendy account needs a fresh login. Offer interactive sign-in.
    case signIn
    /// The connection was lost. Reconnect before opening new streams.
    case disconnected
    /// The camera producer restarted. Reopen the stream and reset the decoder.
    case restart
    /// An operation was interrupted or its handle has already been closed.
    case closed
    /// The camera itself needs credentials. Configure them on the device.
    case cameraCredentials
    /// More than one match exists. Refresh the inventory and select a unique ID.
    case ambiguous
    /// The selected device or camera could not be found.
    case missing
    /// The request, deployment settings, or current session state is invalid.
    case invalid
    /// The credential store could not read or commit a session record.
    case storage
    /// The protected session needs a new foreground unlock.
    case locked
    /// The device no longer recognizes the protected login. Re-enroll in a new slot.
    case invalidated
    /// The device or app cannot currently satisfy the selected unlock policy.
    case unlockUnavailable
    /// Automatic recovery timed out before a new picture appeared.
    case stalled
    /// The operation failed without a more specific recovery action.
    case failed
    /// The required hardware signing identity is unavailable on this system.
    case hardwareUnavailable

    /// A short message suitable for display to the user.
    public var errorDescription: String? {
        switch self {
        case .signIn: "Sign in again to continue."
        case .disconnected: "Connection lost. Reconnect to the device."
        case .restart: "The camera restarted. Open the stream again."
        case .closed: "The session is closed."
        case .cameraCredentials: "The camera requires credentials."
        case .ambiguous: "Choose a camera by its stable ID."
        case .missing: "The requested device or camera is unavailable."
        case .invalid: "Check the account settings and device identifiers."
        case .storage: "The saved session could not be accessed."
        case .locked: "Unlock the session to continue."
        case .invalidated: "Your saved login is no longer valid on this device. Set up a new login."
        case .unlockUnavailable: "This device cannot currently use the selected unlock method."
        case .stalled: "No video was displayed after reconnecting. Check the camera and try again."
        case .failed: "The camera request failed."
        case .hardwareUnavailable: "This login requires Secure Enclave signing on a compatible device running iOS 26 or macOS 26 or later."
        }
    }
}

/// An enrolled device in the signed-in account.
public struct Asset: Decodable, Hashable, Identifiable, Sendable {
    /// The Cloud inventory identifier to use for connections.
    public let id: String
    /// A display label that may be shared by multiple devices.
    public let name: String
}

/// An eligible H.264 camera. Match by stable ID when discovery order changes.
public struct Camera: Decodable, Hashable, Identifiable, Sendable {
    /// A stable identifier scoped to the device that listed this camera.
    public let id: String
    /// A display label that may be shared by multiple cameras.
    public let name: String
}

/// A shared connection to one enrolled device.
///
/// Each call to `open` creates an independent subscription.
/// Close individual streams as viewers leave and close the device after the
/// last viewer leaves.
public final class Device: Sendable {
    private let handle: Int64
    init(_ handle: Int64) { self.handle = handle }

    /// Connects directly with a trusted exported Wendy login.
    ///
    /// For a browser session, use ``Account/connect(to:)`` instead.
    ///
    /// - Parameters:
    ///   - tenant: The tenant ID bound to the login.
    ///   - asset: The enrolled device's Cloud identifier.
    ///   - login: Exported login JSON containing credentials. Keep it private.
    /// - Returns: A connection owned by the caller.
    /// - Throws: ``WendyClientError/signIn`` if the login needs renewal, or a connection error.
    public static func connect(tenant: String, asset: String, login: Data) async throws -> Device {
        let request = Request(op: "connect", tenant: tenant, asset: asset, login: login)
        guard let id = try await request.run().handle else { throw WendyClientError.failed }
        return Device(id)
    }

    /// Lists eligible cameras on the connected device.
    ///
    /// - Returns: A fresh inventory, possibly empty. Identify cameras by ``Camera/id``.
    /// - Throws: A ``WendyClientError`` if the inventory request fails.
    public func cameras() async throws -> [Camera] {
        try await Request(op: "list", handle: handle).run().cameras ?? []
    }

    /// Lists apps using the same authenticated connection as the camera streams.
    public func apps() async throws -> [InstalledApp] {
        try await Request(op: "apps", handle: handle).run().apps ?? []
    }

    /// Starts an installed app and waits for the agent to acknowledge startup.
    public func startApp(_ app: InstalledApp) async throws {
        _ = try await Request(op: "startApp", handle: handle, id: app.id).run()
    }

    /// Stops an app without removing its files or closing the device connection.
    public func stopApp(_ app: InstalledApp) async throws {
        _ = try await Request(op: "stopApp", handle: handle, id: app.id).run()
    }

    /// Opens an independent stream by resolving the camera's stable ID again.
    ///
    /// - Parameter camera: A camera returned by this device's ``cameras()``.
    /// - Returns: A subscription the caller must close when finished.
    /// - Throws: A selection or connection error. The first read can also fail.
    public func open(_ camera: Camera) async throws -> CameraStream { try await open(camera.id) }

    /// Opens a stream by stable ID, or selects the sole eligible camera.
    ///
    /// - Parameter id: A device-scoped stable ID. Leave empty for automatic selection.
    /// - Returns: An independent stream that retains this device.
    /// - Throws: ``WendyClientError/ambiguous`` for multiple matches,
    ///   ``WendyClientError/missing`` for no match, or a connection error.
    public func open(_ id: String = "") async throws -> CameraStream {
        guard let h = try await Request(op: "open", handle: handle, id: id).run().handle else { throw WendyClientError.failed }
        return CameraStream(h, self)
    }

    /// Ends the connection and all of its streams. Repeated calls are safe.
    public func close() { Request.close(handle) }
    deinit { close() }
}

/// A pull-based sequence of H.264 bytes for one reader.
///
/// A chunk can contain part of a picture or span multiple pictures. Feed chunks
/// in order. Open another stream for each additional reader.
///
/// ```swift
/// let stream = try await device.open(camera)
/// defer { stream.close() }
/// for try await chunk in stream {
///     player.feed(chunk) // Run on the main actor.
/// }
/// ```
///
/// Breaking out of the loop does not close the subscription. Cancelling a task
/// while a read is pending closes this stream and leaves other viewers running.
public final class CameraStream: AsyncSequence, Sendable {
    /// One binary chunk of an Annex B byte stream.
    public typealias Element = Data

    /// The single reader used by a `for try await` loop.
    public struct AsyncIterator: AsyncIteratorProtocol {
        fileprivate var stream: CameraStream?

        /// Waits for the next chunk.
        ///
        /// - Returns: Bytes in stream order, or `nil` after an earlier read threw.
        /// - Throws: The stream error or `CancellationError` on task cancellation.
        public mutating func next() async throws -> Data? {
            guard let stream else { return nil }
            do { return try await stream.next() }
            catch {
                self.stream = nil
                throw error
            }
        }
    }

    /// Creates an iterator over the existing subscription. Use only one at a time.
    public func makeAsyncIterator() -> AsyncIterator { AsyncIterator(stream: self) }

    private let handle: Int64
    private let device: Device
    fileprivate init(_ handle: Int64, _ device: Device) { self.handle = handle; self.device = device }

    /// Reads one chunk without blocking the calling actor.
    ///
    /// - Returns: Owned bytes that remain valid after the stream closes.
    /// - Throws: `CancellationError` if cancelled, or a ``WendyClientError`` that ends
    ///   this subscription. Open a fresh stream to continue.
    public func next() async throws -> Data {
        let result: Result<Data, Error> = await withTaskCancellationHandler {
            await withCheckedContinuation { continuation in
                DispatchQueue.global(qos: .userInitiated).async { [handle] in
                    let chunk = WendyCameraNext(handle)
                    if let code = chunk.failure {
                        defer { free(code) }
                        continuation.resume(returning: .failure(WendyClientError(rawValue: String(cString: code)) ?? .failed))
                    } else if let bytes = chunk.data {
                        continuation.resume(returning: .success(Data(bytesNoCopy: bytes, count: chunk.length, deallocator: .free)))
                    } else {
                        continuation.resume(returning: .success(Data()))
                    }
                }
            }
        } onCancel: { close() }
        try Task.checkCancellation()
        return try result.get()
    }

    /// Interrupts a pending read and releases only this stream. Repeated calls are safe.
    public func close() { Request.close(handle) }
    deinit { close() }
}

/// An H.264 decoder for display without a calibration sink. Attach it using ``CameraView/init(player:)``.
public typealias CameraPlayer = VideoDecoder<DisplayOnly>
