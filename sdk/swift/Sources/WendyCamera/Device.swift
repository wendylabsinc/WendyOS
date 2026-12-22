import Foundation
import WendyNative

public enum CameraError: String, Error, Sendable {
    case signIn, disconnected, restart, closed, cameraCredentials, ambiguous, missing, failed
}
public struct Camera: Decodable, Sendable {
    public let id: String
    public let name: String
}

struct Reply: Decodable {
    var url: URL?
    var profile: Account.Profile?
    var handle: Int64?
    var cameras: [Camera]?
    var error: String?
}
struct Request: Encodable, Sendable {
    var op: String
    var handle: Int64?
    var tenant: String?
    var asset: String?
    var login: Data?
    var id: String?
    var settings: Account.Settings?
    var email: String?
    var redirect: URL?
    var callback: URL?

    func send() throws -> Reply {
        var bytes = try JSONEncoder().encode(self)
        bytes.append(0)
        let raw = bytes.withUnsafeMutableBytes { WendyCameraCall($0.bindMemory(to: CChar.self).baseAddress) }
        guard let raw else { throw CameraError.failed }
        defer { free(raw) }
        let reply = try JSONDecoder().decode(Reply.self, from: Data(bytes: raw, count: strlen(raw)))
        if let code = reply.error { throw CameraError(rawValue: code) ?? .failed }
        return reply
    }
    func run() async throws -> Reply {
        try await withCheckedThrowingContinuation { continuation in
            DispatchQueue.global(qos: .userInitiated).async {
                continuation.resume(with: Result { try send() })
            }
        }
    }
}
public final class Device: Sendable {
    private let handle: Int64
    init(_ handle: Int64) { self.handle = handle }
    public static func connect(tenant: String, asset: String, login: Data) async throws -> Device {
        guard let id = try await Request(op: "connect", tenant: tenant, asset: asset, login: login).run().handle else { throw CameraError.failed }
        return Device(id)
    }
    public func cameras() async throws -> [Camera] {
        try await Request(op: "list", handle: handle).run().cameras ?? []
    }
    public func open(_ id: String) async throws -> CameraStream {
        guard let h = try await Request(op: "open", handle: handle, id: id).run().handle else { throw CameraError.failed }
        return CameraStream(h, self)
    }
    public func close() { _ = try? Request(op: "close", handle: handle).send() }
    deinit { close() }
}
public final class CameraStream: Sendable {
    private let handle: Int64
    private let device: Device
    fileprivate init(_ handle: Int64, _ device: Device) { self.handle = handle; self.device = device }
    /// One reader per subscription. Cancelling a pending read closes this stream.
    public func next() async throws -> Data {
        try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { continuation in
                DispatchQueue.global(qos: .userInitiated).async { [handle] in
                    let chunk = WendyCameraNext(handle)
                    if let code = chunk.failure {
                        defer { free(code) }
                        continuation.resume(throwing: CameraError(rawValue: String(cString: code)) ?? .failed)
                    } else if let bytes = chunk.data {
                        continuation.resume(returning: Data(bytesNoCopy: bytes, count: chunk.length, deallocator: .free))
                    } else {
                        continuation.resume(returning: Data())
                    }
                }
            }
        } onCancel: { close() }
    }
    public func close() { _ = try? Request(op: "close", handle: handle).send() }
    deinit { close() }
}

@available(macOS 15.0, *)
public typealias CameraPlayer = VideoDecoder<DisplayOnly>
@available(macOS 15.0, *)
public extension VideoDecoder where Sink == DisplayOnly {
    convenience init() { self.init(sink: DisplayOnly()) }
}
