import Foundation
import AuthenticationServices
import SwiftUI

/// Owns one operator login and opens independent device connections.
///
/// Use ``WendyClient`` for a single observable selection. Use an account
/// directly when an app needs several devices at once. A credential store
/// lets the app resume after relaunch.
///
/// Finish or cancel each login before beginning another. Close active devices
/// before switching operators. Closing an account and signing out are distinct
/// operations. Only ``signOut()`` attempts revocation and credential deletion.
public final class Account: Sendable {
    /// Where this account keeps its operator signing key. Use a different
    /// credential slot for each identity and only one writer per slot.
    public enum Identity: Sendable {
        /// Generate and manage the signing key in software. This is the default.
        case software

        /// Require a Secure Enclave ML-DSA-65 key on macOS or iOS 26 or later.
        ///
        /// Use a new login to enroll the public key. Restore requires the
        /// same mode and device. There is no software fallback or automatic
        /// migration. Protect the session record because it still contains
        /// credentials and a device-bound key reference.
        case secureEnclave

        func checkSupport() throws {
            if self == .secureEnclave && !EnclaveSigner.isAvailable {
                throw WendyClientError.hardwareUnavailable
            }
        }
    }

    /// Trusted service locations and OAuth registration for one deployment.
    ///
    /// Bundle these values with the app or obtain them from trusted configuration.
    /// Never derive them from a browser callback. Validation occurs when creating
    /// the account.
    public struct Settings: Codable, Sendable {
        /// HTTPS origin of the authentication service.
        public let authBase: String
        /// OAuth client identifier registered for this application.
        public let clientID: String
        /// Audience requested for operator certificate issuance.
        public let identityResource: String
        /// HTTPS certificate endpoint ending in `/v1/identity/certificate`.
        public let identityEndpoint: String
        /// Audience requested for Cloud API access.
        public let cloudResource: String
        /// Cloud service authority, including port 443, such as `api.example.com:443`.
        public let cloudGRPC: String
        /// Expected HTTPS issuer for relay grants.
        public let relayIssuer: String

        /// Describes a deployment without contacting its services.
        ///
        /// - Parameters:
        ///   - authBase: HTTPS authentication origin without a path.
        ///   - clientID: The registered OAuth client ID.
        ///   - identityResource: Certificate service audience.
        ///   - identityEndpoint: Certificate issuance URL.
        ///   - cloudResource: Cloud API audience.
        ///   - cloudGRPC: Cloud hostname and port.
        ///   - relayIssuer: HTTPS relay issuer origin.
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

    /// The identity returned by successful sign-in or restoration.
    public struct Profile: Decodable, Equatable, Sendable {
        /// The tenant ID associated with this operator login.
        public let tenant: String
        /// Email supplied by the identity provider.
        public let email: String?
        /// Operator display name, when available.
        public let name: String?
        /// Subject identifier scoped to the issuer.
        public let subject: String?
        /// Operator principal bound to the certificate.
        public let principal: String?
        /// Issuer that authenticated the operator.
        public let issuer: String?
        /// Organization display name, when available.
        public let organization: String?
        /// An advisory about the session, such as a problem saving the login.
        public let profileWarning: String?
    }

    private let handle: Int64

    /// Creates a signed-out account. Call ``restore()`` or sign in before listing devices.
    ///
    /// - Parameters:
    ///   - settings: Trusted settings for the intended deployment.
    ///   - store: A store dedicated to one account. The default keeps the login in memory.
    ///   - identity: The required signing-key policy for new and restored logins.
    /// - Throws: ``WendyClientError/invalid`` for rejected deployment settings, or
    ///   ``WendyClientError/hardwareUnavailable`` if Secure Enclave support is absent.
    ///   Actual key creation occurs during enrollment and may still fail.
    public init(settings: Settings, store: (any CredentialStore)? = nil, identity: Identity = .software) async throws {
        try Task.checkCancellation()
        try identity.checkSupport()
        let request = Request(op: "account", settings: settings)
        guard let h = try await request.run(store: store, identity: identity).handle else {
            throw WendyClientError.failed
        }
        handle = h
    }

    /// Loads a saved session and refreshes credentials when needed.
    ///
    /// - Returns: The restored operator profile.
    /// - Throws: ``WendyClientError/signIn`` if a new login is needed,
    ///   ``WendyClientError/storage`` if the store is unavailable, or a connection error.
    public func restore() async throws -> Profile {
        guard let profile = try await Request(op: "restore", handle: handle).run().profile else {
            throw WendyClientError.failed
        }
        return profile
    }

    /// Fetches the account's Cloud device inventory.
    ///
    /// - Parameter onlineOnly: Whether to exclude devices reported offline.
    /// - Returns: The matching assets. Online status can change before connection.
    /// - Throws: ``WendyClientError/signIn`` if the session needs a login, or a request error.
    public func assets(onlineOnly: Bool = false) async throws -> [Asset] {
        try await Request(op: "assets", handle: handle, onlineOnly: onlineOnly).run().assets ?? []
    }

    /// Signs in through SwiftUI's `webAuthenticationSession` environment value.
    ///
    /// Configure the app's associated domain for the registered HTTPS callback.
    ///
    /// - Parameters:
    ///   - email: Optional hint for account discovery. Empty opens universal login.
    ///   - redirect: The registered HTTPS URL ending in `/auth/callback`.
    ///   - browser: The system authentication presenter for the current window.
    /// - Returns: The authenticated profile.
    /// - Throws: `CancellationError` on dismissal or task cancellation, or an
    ///   authentication or browser error.
    @MainActor
    public func signIn(email: String = "", redirect: URL, using browser: WebAuthenticationSession) async throws -> Profile {
        guard let host = redirect.host else { throw WendyClientError.invalid }
        return try await signIn(email: email, redirect: redirect) { url in
            do {
                return try await browser.authenticate(
                    using: url, callback: .https(host: host, path: redirect.path), additionalHeaderFields: [:])
            } catch ASWebAuthenticationSessionError.canceledLogin {
                throw CancellationError()
            }
        }
    }

    /// Presents a single browser login using an app-supplied presenter on the main actor.
    ///
    /// - Parameters:
    ///   - email: Optional hint for account discovery.
    ///   - redirect: The app's registered HTTPS `/auth/callback` URL.
    ///   - present: Open the authorization URL and return the full callback URL.
    ///     Throw `CancellationError` on dismissal. Keep both URLs private.
    /// - Returns: The authenticated profile.
    /// - Throws: The presenter's error or an authentication failure. The SDK
    ///   cancels the pending login if presentation or completion fails.
    @MainActor
    public func signIn(email: String = "", redirect: URL,
                       present: (URL) async throws -> URL) async throws -> Profile {
        let attempt = try await begin(email: email, redirect: redirect)
        do {
            try Task.checkCancellation()
            let callback = try await present(attempt.url)
            try Task.checkCancellation()
            return try await complete(attempt, callback: callback)
        } catch {
            try? await cancelLogin(attempt)
            throw error
        }
    }

    /// A browser login bound to the account that started it.
    public struct LoginAttempt: Sendable {
        /// Private authorization URL to open in the system browser.
        public let url: URL
        fileprivate let id: String
    }

    /// Starts a login for an app that handles browser callbacks as events.
    ///
    /// Call ``complete(_:callback:)`` or ``cancelLogin(_:)`` before starting another attempt.
    ///
    /// - Parameters:
    ///   - email: Account discovery hint. Pass an empty string for universal login.
    ///   - redirect: The app's registered HTTPS `/auth/callback` URL.
    /// - Returns: An attempt to keep alongside the browser presentation.
    /// - Throws: A login setup error or `CancellationError`.
    public func begin(email: String, redirect: URL) async throws -> LoginAttempt {
        let request = Request(op: "begin", handle: handle, email: email, redirect: redirect)
        let reply = try await request.run()
        guard let id = reply.attempt, !id.isEmpty else { throw WendyClientError.failed }
        guard let url = reply.url, url.scheme == "https", url.host != nil else {
            try? await Request(op: "cancelLogin", handle: handle, attempt: id).cleanUpLogin()
            throw WendyClientError.failed
        }
        return LoginAttempt(url: url, id: id)
    }

    /// Consumes the current login attempt and validates the browser response.
    ///
    /// - Parameters:
    ///   - attempt: The attempt that opened this browser.
    ///   - callback: The unmodified callback URL. Never log it.
    /// - Returns: The authenticated profile.
    /// - Throws: An authentication error for an invalid, rejected or expired attempt.
    ///   Begin a fresh attempt before retrying.
    public func complete(_ attempt: LoginAttempt, callback: URL) async throws -> Profile {
        guard let profile = try await Request(op: "complete", handle: handle, callback: callback, attempt: attempt.id).run().profile else {
            throw WendyClientError.failed
        }
        return profile
    }

    /// Discards this login even when the calling task is already cancelled.
    ///
    /// - Throws: ``WendyClientError/closed`` if the account was released.
    public func cancelLogin(_ attempt: LoginAttempt) async throws {
        try await Request(op: "cancelLogin", handle: handle, attempt: attempt.id).cleanUpLogin()
    }

    /// Connects to a device from the current inventory.
    ///
    /// - Parameter asset: A result from ``assets(onlineOnly:)``.
    /// - Returns: A device connection owned by the caller.
    /// - Throws: A login or connection error.
    public func connect(to asset: Asset) async throws -> Device { try await connect(asset: asset.id) }

    /// Connects directly using a known Cloud asset ID.
    ///
    /// - Parameter asset: The inventory identifier for this deployment and tenant.
    /// - Returns: A new device connection. Close it before signing out.
    /// - Throws: ``WendyClientError/signIn`` when login is required, or a connection error.
    public func connect(asset: String) async throws -> Device {
        guard let id = try await Request(op: "connectAccount", handle: handle, asset: asset).run().handle else {
            throw WendyClientError.failed
        }
        return Device(id)
    }

    /// Attempts to revoke the login and delete saved credentials.
    ///
    /// Close any device connections first. Existing devices use independent
    /// credentials. The account can sign in again after sign-out.
    ///
    /// Server revocation is best effort. Success confirms local sign-out only.
    ///
    /// - Throws: A local sign-out error, including a failure to delete saved
    ///   credentials. Interrupted or failed deletion can leave credentials in storage.
    public func signOut() async throws {
        _ = try await Request(op: "signOut", handle: handle).run()
    }

    /// Releases this account and cancels pending work without deleting saved credentials.
    ///
    /// Already-open devices have their own lifetimes. Repeated calls are safe.
    public func close() { Request.close(handle) }
    deinit { close() }
}
