import Foundation

/// One in-memory operator session. The app owns browser presentation.
/// Close active streams and devices before signing out or switching accounts.
public final class Account: Sendable {
    /// Supply trusted deployment settings from the app, never from a callback.
    public struct Settings: Codable, Sendable {
        public let authBase, clientID, identityResource, identityEndpoint: String
        public let cloudResource, cloudGRPC, relayIssuer: String

        public init(authBase: String, clientID: String, identityResource: String,
                    identityEndpoint: String, cloudResource: String, cloudGRPC: String,
                    relayIssuer: String) {
            self.authBase = authBase
            self.clientID = clientID
            self.identityResource = identityResource
            self.identityEndpoint = identityEndpoint
            self.cloudResource = cloudResource
            self.cloudGRPC = cloudGRPC
            self.relayIssuer = relayIssuer
        }

        enum CodingKeys: String, CodingKey {
            case authBase = "auth_base"
            case clientID = "client_id"
            case identityResource = "identity_resource"
            case identityEndpoint = "identity_endpoint"
            case cloudResource = "cloud_resource"
            case cloudGRPC = "cloud_grpc"
            case relayIssuer = "relay_issuer"
        }
    }

    public struct Profile: Decodable, Sendable {
        public let tenant: String
        public let email, name, subject, principal, issuer, organization: String?
    }

    private let handle: Int64

    public init(settings: Settings) async throws {
        guard let h = try await Request(op: "account", settings: settings).run().handle else {
            throw CameraError.failed
        }
        handle = h
    }

    /// Open the returned URL in the system browser. Use an HTTPS redirect
    /// registered to this app at /auth/callback. Never log either URL.
    public func begin(email: String, redirect: URL) async throws -> URL {
        let request = Request(op: "begin", handle: handle, email: email, redirect: redirect)
        guard let url = try await request.run().url, url.scheme == "https", url.host != nil else {
            throw CameraError.failed
        }
        return url
    }

    public func complete(callback: URL) async throws -> Profile {
        guard let profile = try await Request(op: "complete", handle: handle, callback: callback).run().profile else {
            throw CameraError.failed
        }
        return profile
    }

    public func cancelLogin() async throws {
        _ = try await Request(op: "cancelLogin", handle: handle).run()
    }

    public func connect(asset: String) async throws -> Device {
        guard let id = try await Request(op: "connectAccount", handle: handle, asset: asset).run().handle else {
            throw CameraError.failed
        }
        return Device(id)
    }

    public func signOut() async throws {
        _ = try await Request(op: "signOut", handle: handle).run()
    }

    public func close() { _ = try? Request(op: "close", handle: handle).send() }
    deinit { close() }
}
