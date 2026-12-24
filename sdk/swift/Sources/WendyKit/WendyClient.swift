import Combine
import Foundation
import Observation

/// Manages one account and one selected device on the main actor.
///
/// Store the session in SwiftUI `@State` and read ``snapshot`` in your view,
/// or subscribe to ``publisher`` from a Combine client. Each ``CameraView``
/// can play a different camera on the same connection.
///
/// ```swift
/// try await session.authenticate(settings: settings, store: store) { account in
///     do { return try await account.restore() }
///     catch WendyClientError.signIn {
///         return try await account.signIn(redirect: redirect, using: browser)
///     }
/// }
/// try await session.refreshAssets(onlineOnly: true)
/// ```
///
/// Await each operation before starting the next. Replacing an account
/// cancels pending work except sign-out. Call ``close()`` when leaving the
/// session. Use ``Account`` directly to maintain multiple connections.
@MainActor
@Observable
public final class WendyClient {
    /// The operation currently in progress, suitable for disabling conflicting controls.
    public enum Activity: Equatable, Sendable {
        /// Creating an account and restoring or obtaining its login.
        case authenticating
        /// Fetching the device inventory.
        case refreshingAssets
        /// Opening the indicated device and fetching its cameras.
        case connecting(assetID: String)
        /// Refreshing camera inventory on the selected device.
        case refreshingCameras
        /// Clearing credentials and attempting to revoke the login.
        case signingOut
    }

    /// A session-owned device and its latest successful camera inventory.
    public struct Connection: Sendable {
        /// The Cloud asset ID used to open this connection.
        public let assetID: String
        /// Share this device between viewers. Use the session to disconnect it.
        public let device: Device
        /// The last successful list of eligible cameras, possibly empty.
        public fileprivate(set) var cameras: [Camera]
    }

    /// A consistent view of the account, inventories and pending work.
    ///
    /// A refresh retains earlier results until it succeeds. A sign-in requirement
    /// clears the account. A lost device connection clears the selected device.
    public struct Snapshot: Sendable {
        /// The signed-in operator, absent for standalone exported logins.
        public fileprivate(set) var profile: Account.Profile?
        /// The last fetched devices. A value of `nil` means no inventory yet.
        public fileprivate(set) var assets: [Asset]?
        /// The selected device, available immediately after connection.
        public fileprivate(set) var connection: Connection?
        /// The active request, or `nil` when idle.
        public fileprivate(set) var activity: Activity?
        /// The last operation failure. Starting a request clears this value.
        public fileprivate(set) var error: WendyClientError?
        /// Local deletion has not been confirmed. Keep private content hidden
        /// and offer another call to ``WendyClient/signOut()``.
        public fileprivate(set) var signOutPending = false
    }

    /// The latest state. SwiftUI observes this property directly.
    public private(set) var snapshot = Snapshot() {
        didSet { publish() }
    }

    // A subscriber may synchronously close the session. Finish notifying all
    // readers before sending the newest snapshot so none end on stale state.
    private func publish() {
        guard let subject else { return }
        if publishing {
            pending = true
            return
        }
        publishing = true
        repeat {
            pending = false
            subject.send(snapshot)
        } while pending
        publishing = false
    }

    /// Publishes the current snapshot immediately and subsequent changes on the main actor.
    ///
    /// Subscribe on the main actor. Cancelling a subscription stops observation
    /// only. Use ``cancel()`` to interrupt the active request.
    public var publisher: AnyPublisher<Snapshot, Never> {
        if let subject { return subject.eraseToAnyPublisher() }
        let changes = CurrentValueSubject<Snapshot, Never>(snapshot)
        subject = changes
        return changes.eraseToAnyPublisher()
    }

    @ObservationIgnored private var publishing = false
    @ObservationIgnored private var pending = false
    @ObservationIgnored private var subject: CurrentValueSubject<Snapshot, Never>?
    @ObservationIgnored private var protection: ForegroundUnlock?
    @ObservationIgnored private var account: Account?
    // Never expose an account awaiting deletion to device or inventory calls.
    @ObservationIgnored private var pendingDeletion: Account?
    @ObservationIgnored private var cancelWork: (@Sendable () -> Void)?
    @ObservationIgnored private var generation = 0

    /// Creates an idle session with no account or device.
    public init() {}

    #if compiler(>=6.2)
    isolated deinit {
        reset()
        subject?.send(Snapshot())
        subject?.send(completion: .finished)
    }
    #else
    deinit {
        // On older toolchains deinit can run off the main actor. Read only
        // Sendable stored properties, bypassing Observation and Combine.
        cancelWork?()
        protection?.end()
        pendingDeletion?.close()
        _snapshot.connection?.device.close()
        account?.close()
    }
    #endif

    /// Replaces the account and runs the supplied login flow on the main actor.
    ///
    /// The session owns the new account. A failed replacement leaves the previous
    /// account closed. Call ``refreshAssets(onlineOnly:)`` after success.
    ///
    /// - Parameters:
    ///   - settings: Trusted settings for the deployment.
    ///   - store: A dedicated credential slot, or `nil` for in-memory login.
    ///   - identity: The signing-key policy required for this login and its restoration.
    ///   - login: Restore a session or present a browser and return the resulting profile.
    /// - Throws: ``WendyClientError/invalid`` during sign-out, a login failure, or
    ///   `CancellationError` when interrupted or superseded.
    public func authenticate(
        settings: Account.Settings, store: (any CredentialStore)? = nil,
        identity: Account.Identity = .software,
        using login: @escaping @MainActor (Account) async throws -> Account.Profile
    ) async throws {
        try Task.checkCancellation()
        guard snapshot.activity != .signingOut else { throw WendyClientError.invalid }
        reset()
        try await perform(.authenticating, starting: Snapshot()) {
            let candidate = try await Account(settings: settings, store: store, identity: identity)
            return try await withTaskCancellationHandler {
                do { return (candidate, try await login(candidate)) }
                catch {
                    candidate.close()
                    throw error
                }
            } onCancel: {
                candidate.close()
            }
        } commit: { state, result in
            account = result.0
            state.profile = result.1
        }
    }

    func unlock(
        settings: Account.Settings, store: any CredentialStore, access: ForegroundUnlock,
        identity: Account.Identity = .software,
        using login: @escaping @MainActor (Account) async throws -> Account.Profile
    ) async throws {
        do {
            try await authenticate(settings: settings, store: store, identity: identity) { [self, access] account in
                try Task.checkCancellation()
                protection = access
                try await access.start { [weak self, weak access] in
                    guard let self, let access, protection === access else { return }
                    if snapshot.activity == .signingOut {
                        close()
                        return
                    }
                    reset()
                    snapshot = Snapshot(error: .locked)
                }
                return try await login(account)
            }
        } catch {
            if protection === access { reset() }
            throw error
        }
    }

    /// Updates the current account's device inventory.
    ///
    /// - Parameter onlineOnly: Request only devices reported online by Wendy Cloud.
    /// - Throws: ``WendyClientError/signIn`` without an active account, or a request error.
    public func refreshAssets(onlineOnly: Bool = false) async throws {
        guard let account else { throw WendyClientError.signIn }
        try await perform(.refreshingAssets) {
            try await account.assets(onlineOnly: onlineOnly)
        } commit: { $0.assets = $1 }
    }

    /// Connects without requesting camera access. Call ``refreshCameras()`` to load video sources.
    ///
    /// - Parameter asset: A device from the active account's inventory.
    /// - Throws: ``WendyClientError/signIn`` without an account, ``WendyClientError/invalid``
    ///   if already connected or busy, or a discovery or connection failure.
    ///   Call ``disconnect()`` before switching devices.
    public func connect(to asset: Asset) async throws {
        guard let account else { throw WendyClientError.signIn }
        try await connect(assetID: asset.id) { try await account.connect(to: asset) }
    }

    /// Opens a standalone device connection without creating an account.
    ///
    /// Call ``close()`` first if the session already owns an account.
    ///
    /// - Parameters:
    ///   - tenant: The tenant ID bound to the exported login.
    ///   - asset: The device's Cloud inventory identifier.
    ///   - login: Private exported login JSON.
    /// - Throws: ``WendyClientError/invalid`` if busy, signed in or connected, or a
    ///   credential or connection error.
    public func connect(tenant: String, asset: String, login: Data) async throws {
        guard account == nil, pendingDeletion == nil else { throw WendyClientError.invalid }
        try await connect(assetID: asset) {
            try await Device.connect(tenant: tenant, asset: asset, login: login)
        }
    }

    func connect(assetID: String, open: @escaping @MainActor () async throws -> Device) async throws {
        guard snapshot.connection == nil else { throw WendyClientError.invalid }
        try await perform(.connecting(assetID: assetID)) {
            let device = try await open()
            return Connection(assetID: assetID, device: device, cameras: [])
        } commit: { $0.connection = $1 }
    }

    /// Updates camera inventory without replacing the selected device.
    ///
    /// - Throws: ``WendyClientError/disconnected`` without a connection, or a request error.
    public func refreshCameras() async throws {
        guard let device = snapshot.connection?.device else { throw WendyClientError.disconnected }
        try await perform(.refreshingCameras) {
            try await device.cameras()
        } commit: { $0.connection?.cameras = $1 }
    }

    /// Requests cancellation of the active operation. Await its completion before retrying.
    public func cancel() { cancelWork?() }

    /// Cancels device setup or camera discovery and closes all streams on this device.
    ///
    /// The signed-in account and its asset inventory remain available.
    public func disconnect() {
        var state = snapshot
        switch state.activity {
        case .connecting, .refreshingCameras:
            invalidate()
            state.activity = nil
        default:
            guard state.connection != nil else { return }
        }
        state.connection?.device.close()
        state.connection = nil
        snapshot = state
    }

    /// Removes private content immediately and attempts to delete the saved login.
    /// Server revocation is best effort. Success confirms local sign-out only.
    ///
    /// If deletion fails or is interrupted, the login may remain on disk.
    /// Retry while ``Snapshot/signOutPending`` is true. Closing the session,
    /// replacing the account or losing foreground access discards the retry handle.
    ///
    /// - Throws: ``WendyClientError/signIn`` without an account, ``WendyClientError/invalid``
    ///   during another sign-out, or the underlying deletion error.
    public func signOut() async throws {
        try Task.checkCancellation()
        guard snapshot.activity != .signingOut else { throw WendyClientError.invalid }
        guard let target = account ?? pendingDeletion else { throw WendyClientError.signIn }
        invalidate()
        snapshot.connection?.device.close()
        account = nil
        pendingDeletion = target
        defer { if pendingDeletion !== target { target.close() } }
        try await perform(.signingOut, starting: Snapshot()) {
            try await target.signOut()
        } commit: { _, _ in
            pendingDeletion = nil
            protection?.end()
            protection = nil
        }
    }

    /// Cancels work and releases the account and device without deleting saved credentials.
    ///
    /// The same session can be used again. To revoke the login, use ``signOut()`` first.
    /// If sign-out is underway, wait for it to finish before authenticating again.
    public func close() {
        if snapshot.activity == .signingOut {
            // An in-flight store deletion can outlive cancellation. Keep the
            // session busy until it returns so it cannot erase the next login.
            pendingDeletion = nil
            protection?.end()
            protection = nil
            cancel()
            return
        }
        // A Combine observer may call close in response to an empty snapshot.
        guard account != nil || pendingDeletion != nil || snapshot.connection != nil || snapshot.activity != nil || snapshot.error != nil else {
            return
        }
        reset()
        snapshot = Snapshot()
    }

    private func reset() {
        invalidate()
        protection?.end()
        protection = nil
        snapshot.connection?.device.close()
        pendingDeletion?.close()
        pendingDeletion = nil
        account?.close()
        account = nil
    }

    private func invalidate() {
        generation &+= 1
        cancelWork?()
        cancelWork = nil
    }

    // Publish complete snapshots. A previous operation can return after close,
    // disconnect or account replacement, even when its presenter ignores cancellation.
    private func perform<Value: Sendable>(
        _ activity: Activity, starting: Snapshot? = nil,
        work: @escaping @MainActor () async throws -> Value,
        commit: (inout Snapshot, Value) -> Void
    ) async throws {
        // Account transitions have already checked cancellation and released
        // the previous handles. Always publish their empty starting snapshot.
        if starting == nil { try Task.checkCancellation() }
        guard cancelWork == nil else { throw WendyClientError.invalid }
        let token = generation
        let task = Task {
            try Task.checkCancellation()
            return try await work()
        }
        cancelWork = { task.cancel() }
        var initial = starting ?? snapshot
        initial.activity = activity
        initial.error = nil
        snapshot = initial
        let result = await withTaskCancellationHandler {
            await task.result
        } onCancel: {
            task.cancel()
        }
        guard generation == token else { throw CancellationError() }
        cancelWork = nil
        var next = snapshot
        next.activity = nil
        defer {
            next.signOutPending = pendingDeletion != nil
            snapshot = next
        }
        guard !task.isCancelled, !Task.isCancelled else { throw CancellationError() }
        switch result {
        case .success(let value):
            commit(&next, value)
        case .failure(is CancellationError):
            throw CancellationError()
        case .failure(let error):
            let failure = error as? WendyClientError ?? .failed
            if failure == .signIn {
                reset()
                next = Snapshot()
            } else if failure == .closed || failure == .disconnected {
                next.connection?.device.close()
                next.connection = nil
            }
            next.error = failure
            throw failure
        }
    }
}
