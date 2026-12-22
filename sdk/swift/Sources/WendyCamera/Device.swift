import Foundation
import WendyPlayback
import WendyNative

public enum CameraError: String, LocalizedError, Sendable {
    case signIn, disconnected, restart, closed, cameraCredentials, ambiguous, missing, invalid, storage, stalled, failed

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
        case .stalled: "No video was displayed after reconnecting. Check the camera and try again."
        case .failed: "The camera request failed."
        }
    }
}

/// An enrolled device in the signed-in account.
public struct Asset: Decodable, Hashable, Identifiable, Sendable {
    public let id: String
    public let name: String
}

/// A camera's stable identity survives discovery order changes.
public struct Camera: Decodable, Hashable, Identifiable, Sendable {
    public let id: String
    public let name: String
}

/// A single device connection. Closing it also closes all of its camera streams.
public final class Device: Sendable {
    private let handle: Int64
    init(_ handle: Int64) { self.handle = handle }

    /// Use a trusted exported session. For interactive sign-in use Account.connect(to:).
    public static func connect(tenant: String, asset: String, login: Data) async throws -> Device {
        let request = Request(op: "connect", tenant: tenant, asset: asset, login: login)
        guard let id = try await request.run().handle else { throw CameraError.failed }
        return Device(id)
    }

    public func cameras() async throws -> [Camera] {
        try await Request(op: "list", handle: handle).run().cameras ?? []
    }

    public func open(_ camera: Camera) async throws -> CameraStream { try await open(camera.id) }

    /// With an empty ID, opening succeeds only for a single eligible camera.
    public func open(_ id: String = "") async throws -> CameraStream {
        guard let h = try await Request(op: "open", handle: handle, id: id).run().handle else { throw CameraError.failed }
        return CameraStream(h, self)
    }

    public func close() { Request.close(handle) }
    deinit { close() }
}

/// A single-reader, pull-based H.264 sequence. Each element is an Annex B
/// chunk and can span picture boundaries. Use a separate stream per viewer.
/// Close the stream on early exit. Cancelling a pending read also closes it.
public final class CameraStream: AsyncSequence, Sendable {
    public typealias Element = Data

    public struct AsyncIterator: AsyncIteratorProtocol {
        fileprivate let stream: CameraStream
        public mutating func next() async throws -> Data? { try await stream.next() }
    }

    public func makeAsyncIterator() -> AsyncIterator { AsyncIterator(stream: self) }

    private let handle: Int64
    private let device: Device
    fileprivate init(_ handle: Int64, _ device: Device) { self.handle = handle; self.device = device }

    /// One reader per subscription. Cancelling a pending read closes this stream.
    public func next() async throws -> Data {
        let result: Result<Data, Error> = await withTaskCancellationHandler {
            await withCheckedContinuation { continuation in
                DispatchQueue.global(qos: .userInitiated).async { [handle] in
                    let chunk = WendyCameraNext(handle)
                    if let code = chunk.failure {
                        defer { free(code) }
                        continuation.resume(returning: .failure(CameraError(rawValue: String(cString: code)) ?? .failed))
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

    public func close() { Request.close(handle) }
    deinit { close() }
}

public typealias CameraPlayer = VideoDecoder<DisplayOnly>
