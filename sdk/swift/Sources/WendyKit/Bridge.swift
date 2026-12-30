import Foundation
#if WENDY_SDK
internal import CWendyHost
#else
internal import WendyNative
#endif

struct Reply: Decodable, Sendable {
    var url: URL?
    var attempt: String?
    var profile: Account.Profile?
    var handle: Int64?
    var assets: [Asset]?
    var cameras: [Camera]?
    var apps: [InstalledApp]?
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
    var attempt: String?
    var onlineOnly: Bool?

    private func send(operation: Int64? = nil, store: (any CredentialStore)? = nil, identity: Account.Identity = .software) throws -> Reply {
        var bytes: Data
        do { bytes = try JSONEncoder().encode(self) }
        catch {
            if let operation { WendyCameraCancel(operation) }
            throw error
        }
        bytes.append(0)
        let raw = bytes.withUnsafeMutableBytes { buffer -> UnsafeMutablePointer<CChar>? in
            let request = buffer.bindMemory(to: CChar.self).baseAddress
            if identity == .secureEnclave {
                let callbacks = store.map { StoreBox($0).retainedCallbacks() } ?? WendyCredentialStore()
                return WendyCameraOpaqueAccount(request, callbacks, EnclaveSigner.callbacks())
            }
            if let store { return WendyCameraAccount(request, StoreBox(store).retainedCallbacks()) }
            if let operation { return WendyCameraRun(operation, request) }
            return WendyCameraCall(request)
        }
        guard let raw else { throw WendyClientError.failed }
        defer { free(raw) }
        let reply = try JSONDecoder().decode(Reply.self, from: Data(bytes: raw, count: strlen(raw)))
        if let code = reply.error { throw WendyClientError(rawValue: code) ?? .failed }
        return reply
    }

    static func close(_ handle: Int64) {
        _ = try? Request(op: "close", handle: handle).send()
    }

    /// Native calls may block. Reserve the operation before installing the
    /// cancellation handler so cancellation can also win before dispatch.
    func run(store: (any CredentialStore)? = nil, identity: Account.Identity = .software) async throws -> Reply {
        try Task.checkCancellation()
        let operation = store == nil && identity == .software ? WendyCameraStart() : nil
        return try await withTaskCancellationHandler {
            let result: Result<Reply, Error> = await withCheckedContinuation { continuation in
                DispatchQueue.global(qos: .userInitiated).async {
                    continuation.resume(returning: Result { try send(operation: operation, store: store, identity: identity) })
                }
            }
            if Task.isCancelled {
                if case .success(let reply) = result { await discard(reply) }
                throw CancellationError()
            }
            return try result.get()
        } onCancel: {
            if let operation { WendyCameraCancel(operation) }
        }
    }

    // Native work can finish between cancellation and delivery to Swift.
    func discard(_ reply: Reply) async {
        if let h = reply.handle { Self.close(h) }
        if op == "begin", let attempt = reply.attempt {
            try? await Request(op: "cancelLogin", handle: handle, attempt: attempt).cleanUpLogin()
        }
    }

    /// Cancelling a browser sheet must also clear its pending PKCE attempt,
    /// even when the caller's task has already been cancelled.
    func cleanUpLogin() async throws {
        try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Void, Error>) in
            DispatchQueue.global(qos: .userInitiated).async {
                continuation.resume(with: Result { _ = try send() })
            }
        }
    }
}
