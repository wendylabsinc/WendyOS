import Foundation
import AuthenticationServices
import SwiftUI

/// One operator session. Supply a store to resume it across launches.
/// Close active streams and devices before signing out or switching accounts.
/// Finish or cancel each browser flow before starting another on this account.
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

    public struct Profile: Decodable, Equatable, Sendable {
        public let tenant: String
        public let email, name, subject, principal, issuer, organization: String?
        public let profileWarning: String?
    }

    private let handle: Int64

    public init(settings: Settings, store: (any CredentialStore)? = nil) async throws {
        guard let h = try await Request(op: "account", settings: settings).run(store: store).handle else {
            throw CameraError.failed
        }
        handle = h
    }

    /// Load a stored session. A missing or revoked login throws CameraError.signIn.
    public func restore() async throws -> Profile {
        guard let profile = try await Request(op: "restore", handle: handle).run().profile else {
            throw CameraError.failed
        }
        return profile
    }

    public func assets(onlineOnly: Bool = false) async throws -> [Asset] {
        try await Request(op: "assets", handle: handle, onlineOnly: onlineOnly).run().assets ?? []
    }

    /// Present native authentication with SwiftUI's webAuthenticationSession.
    /// The host must register the redirect and configure its associated domain.
    @MainActor
    public func signIn(email: String = "", redirect: URL, using browser: WebAuthenticationSession) async throws -> Profile {
        guard let host = redirect.host else { throw CameraError.invalid }
        return try await signIn(email: email, redirect: redirect) { url in
            do {
                return try await browser.authenticate(
                    using: url, callback: .https(host: host, path: redirect.path), additionalHeaderFields: [:])
            } catch ASWebAuthenticationSessionError.canceledLogin {
                throw CancellationError()
            }
        }
    }

    /// Use a custom browser presenter. Throw CancellationError on dismissal.
    @MainActor
    public func signIn(email: String = "", redirect: URL,
                       present: (URL) async throws -> URL) async throws -> Profile {
        let url = try await begin(email: email, redirect: redirect)
        do {
            try Task.checkCancellation()
            let callback = try await present(url)
            try Task.checkCancellation()
            return try await complete(callback: callback)
        } catch {
            try? await cancelLogin()
            throw error
        }
    }

    /// Open the returned URL in the system browser. Use an HTTPS redirect
    /// registered to this app at /auth/callback. Never log either URL.
    public func begin(email: String, redirect: URL) async throws -> URL {
        let request = Request(op: "begin", handle: handle, email: email, redirect: redirect)
        guard let url = try await request.run().url, url.scheme == "https", url.host != nil else {
            try? await cancelLogin()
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
        try await Request(op: "cancelLogin", handle: handle).cleanUpLogin()
    }

    public func connect(to asset: Asset) async throws -> Device { try await connect(asset: asset.id) }

    public func connect(asset: String) async throws -> Device {
        guard let id = try await Request(op: "connectAccount", handle: handle, asset: asset).run().handle else {
            throw CameraError.failed
        }
        return Device(id)
    }

    public func signOut() async throws {
        _ = try await Request(op: "signOut", handle: handle).run()
    }

    public func close() { Request.close(handle) }
    deinit { close() }
}
