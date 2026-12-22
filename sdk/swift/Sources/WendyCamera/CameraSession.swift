import Combine
import Foundation
import Observation

/// Observable owner of an account and one selected device. Share the device
/// between views to give each camera its own independent subscription.
/// Use Account and Device directly to manage several connections yourself.
/// Call close() when leaving this scope. One operation runs at a time.
/// Replacing the account supersedes any pending request except sign-out.
@MainActor
@Observable
public final class CameraSession {
    public enum Activity: Equatable, Sendable {
        case authenticating
        case refreshingAssets
        case connecting(assetID: String)
        case refreshingCameras
        case signingOut
    }

    public struct Connection: Sendable {
        public let assetID: String
        public let device: Device
        public fileprivate(set) var cameras: [Camera]
    }

    /// A consistent view of the session. A nil inventory has not been fetched.
    /// Refreshes retain the previous inventory until the new request succeeds.
    public struct Snapshot: Sendable {
        public fileprivate(set) var profile: Account.Profile?
        public fileprivate(set) var assets: [Asset]?
        public fileprivate(set) var connection: Connection?
        public fileprivate(set) var activity: Activity?
        public fileprivate(set) var error: CameraError?
    }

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

    /// For Combine consumers, replay the current snapshot on subscription.
    /// Subscribe on the main actor. Cancelling only stops this observation.
    public var publisher: AnyPublisher<Snapshot, Never> {
        if let subject { return subject.eraseToAnyPublisher() }
        let changes = CurrentValueSubject<Snapshot, Never>(snapshot)
        subject = changes
        return changes.eraseToAnyPublisher()
    }

    @ObservationIgnored private var publishing = false
    @ObservationIgnored private var pending = false
    @ObservationIgnored private var subject: CurrentValueSubject<Snapshot, Never>?
    @ObservationIgnored private var account: Account?
    @ObservationIgnored private var cancelWork: (@Sendable () -> Void)?
    @ObservationIgnored private var generation = 0

    public init() {}

    #if compiler(>=6.2)
    isolated deinit {
        reset()
        subject?.send(Snapshot())
        subject?.send(completion: .finished)
    }
    #endif

    /// Replace the current account. Inside the closure restore an existing
    /// login or present a browser with Account.signIn. The session owns the
    /// account and closes it on replacement, failure or logout.
    public func authenticate(
        settings: Account.Settings, store: (any CredentialStore)? = nil,
        using login: @escaping @MainActor (Account) async throws -> Account.Profile
    ) async throws {
        try Task.checkCancellation()
        guard snapshot.activity != .signingOut else { throw CameraError.invalid }
        reset()
        try await perform(.authenticating, starting: Snapshot()) {
            let candidate = try await Account(settings: settings, store: store)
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

    public func refreshAssets(onlineOnly: Bool = false) async throws {
        guard let account else { throw CameraError.signIn }
        try await perform(.refreshingAssets) {
            try await account.assets(onlineOnly: onlineOnly)
        } commit: { $0.assets = $1 }
    }

    public func connect(to asset: Asset) async throws {
        guard let account else { throw CameraError.signIn }
        try await connect(assetID: asset.id) { try await account.connect(to: asset) }
    }

    /// Open a standalone connection using an exported login. Close any
    /// authenticated session first to keep credentials and inventories separate.
    public func connect(tenant: String, asset: String, login: Data) async throws {
        guard account == nil else { throw CameraError.invalid }
        try await connect(assetID: asset) {
            try await Device.connect(tenant: tenant, asset: asset, login: login)
        }
    }

    private func connect(assetID: String, open: @escaping @MainActor () async throws -> Device) async throws {
        guard snapshot.connection == nil else { throw CameraError.invalid }
        try await perform(.connecting(assetID: assetID)) {
            let device = try await open()
            return Connection(assetID: assetID, device: device, cameras: try await device.cameras())
        } commit: { $0.connection = $1 }
    }

    public func refreshCameras() async throws {
        guard let device = snapshot.connection?.device else { throw CameraError.disconnected }
        try await perform(.refreshingCameras) {
            try await device.cameras()
        } commit: { $0.connection?.cameras = $1 }
    }

    /// Interrupt the active request. Await its completion before retrying.
    public func cancel() { cancelWork?() }

    /// Close all subscriptions on this device, retaining the signed-in account.
    public func disconnect() {
        var state = snapshot
        switch state.activity {
        case .connecting, .refreshingCameras:
            invalidate()
            state.activity = nil
        default: break
        }
        state.connection?.device.close()
        state.connection = nil
        snapshot = state
    }

    /// Remove local state immediately, then attempt revocation and credential
    /// deletion. If sign-out throws, saved credentials may still exist.
    public func signOut() async throws {
        try Task.checkCancellation()
        guard let account else { throw CameraError.signIn }
        self.account = nil
        reset()
        defer { account.close() }
        try await perform(.signingOut, starting: Snapshot()) {
            try await account.signOut()
        } commit: { _, _ in }
    }

    /// Cancel outstanding work and drop all account data without deleting
    /// stored credentials. The same model may be used for another account.
    public func close() {
        reset()
        snapshot = Snapshot()
    }

    private func reset() {
        invalidate()
        snapshot.connection?.device.close()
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
        guard cancelWork == nil else { throw CameraError.invalid }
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
        defer { snapshot = next }
        guard !task.isCancelled, !Task.isCancelled else { throw CancellationError() }
        switch result {
        case .success(let value):
            commit(&next, value)
        case .failure(is CancellationError):
            throw CancellationError()
        case .failure(let error):
            let failure = error as? CameraError ?? .failed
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
