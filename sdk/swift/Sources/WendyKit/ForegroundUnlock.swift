import Foundation
import Synchronization
#if os(iOS)
import UIKit
#elseif os(macOS)
import AppKit
#endif

extension WendyClient {
    /// Opens a protected session after a foreground action, such as tapping Unlock.
    ///
    /// The system prompts only here. The session closes its account, device and
    /// streams on iOS background entry or macOS app deactivation. Returning to
    /// the foreground requires another explicit unlock. Call ``close()`` to lock
    /// sooner, for example when the owning window closes.
    ///
    /// - Parameters:
    ///   - settings: Trusted deployment settings.
    ///   - slot: Stable identifier for this operator. Each policy has separate
    ///     storage. Changing policy does not migrate or delete older credentials.
    ///   - policy: Local authentication required for this login. Supply
    ///     `NSFaceIDUsageDescription` on iOS devices supporting Face ID.
    ///   - reason: Nonempty, localized explanation shown in the system prompt.
    ///   - identity: Use the same signing policy at enrollment and on every unlock.
    ///     Choose a fresh slot when switching to a Secure Enclave identity.
    ///   - login: Defaults to restoring the protected login. To enroll, sign
    ///     in through the supplied account. Use it only within this closure
    ///     and open devices through the session after unlock succeeds.
    /// - Throws: ``WendyClientError/locked`` for denial or an inactive app,
    ///   ``WendyClientError/hardwareUnavailable`` for missing hardware signing support,
    ///   ``WendyClientError/unlockUnavailable`` for unsupported authentication,
    ///   ``WendyClientError/invalidated`` for lost enrollment, `CancellationError`
    ///   on dismissal, or an account error.
    @available(iOSApplicationExtension, unavailable)
    @available(macOSApplicationExtension, unavailable)
    public func unlock(
        settings: Account.Settings, slot: String, policy: UnlockPolicy, reason: String,
        identity: Account.Identity = .software,
        using login: @escaping @MainActor (Account) async throws -> Account.Profile = { try await $0.restore() }
    ) async throws {
        try Task.checkCancellation()
        try identity.checkSupport()
        guard ForegroundUnlock.active else { throw WendyClientError.locked }
        let store = try ProtectedKeychain(settings: settings, slot: slot, policy: policy)
        let access = ForegroundUnlock(
            active: { ForegroundUnlock.active },
            authorize: { try await store.authorize(reason: reason) },
            invalidate: { store.invalidate() }
        )
        try await unlock(settings: settings, store: store, access: access, identity: identity, using: login)
    }
}

// One notification token and one authentication context per protected login.
@MainActor final class ForegroundUnlock {
    @available(iOSApplicationExtension, unavailable)
    @available(macOSApplicationExtension, unavailable)
    static var active: Bool {
        #if os(iOS)
        UIApplication.shared.applicationState == .active
        #elseif os(macOS)
        NSApplication.shared.isActive
        #else
        false
        #endif
    }

    #if os(iOS)
    static let background = UIApplication.didEnterBackgroundNotification
    #elseif os(macOS)
    static let background = NSApplication.didResignActiveNotification
    #endif

    private let active: () -> Bool
    private let authorize: @MainActor () async throws -> Void
    private let invalidate: @Sendable () -> Void
    private let center: NotificationCenter
    private nonisolated let observer = Mutex<(any NSObjectProtocol)?>(nil)

    init(
        center: NotificationCenter = .default, active: @escaping () -> Bool,
        authorize: @escaping @MainActor () async throws -> Void, invalidate: @escaping @Sendable () -> Void
    ) {
        self.center = center
        self.active = active
        self.authorize = authorize
        self.invalidate = invalidate
    }

    func start(onBackground: @escaping @MainActor @Sendable () -> Void) async throws {
        try Task.checkCancellation()
        guard active() else { throw WendyClientError.locked }
        let name = Self.background
        observer.withLock { token in
            token = center.addObserver(forName: name, object: nil, queue: .main) { _ in
                MainActor.assumeIsolated { onBackground() }
            }
        }
        try await withTaskCancellationHandler {
            try await authorize()
            try Task.checkCancellation()
            guard active() else { throw WendyClientError.locked }
        } onCancel: { [invalidate] in invalidate() }
    }

    nonisolated func end() {
        observer.withLock { token in
            if let token { center.removeObserver(token) }
            token = nil
        }
        invalidate()
    }
}
