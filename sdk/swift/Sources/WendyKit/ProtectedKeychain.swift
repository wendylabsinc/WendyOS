import Foundation
import LocalAuthentication
import Security
import Synchronization

/// Local authentication required before a protected camera session can start.
public enum UnlockPolicy: String, Sendable {
    /// Accept system authentication, including passcode or password fallback.
    case userPresence
    /// Require biometrics. Changing enrolled fingerprints or faces invalidates the item.
    case biometryCurrentSet

    var policy: LAPolicy {
        self == .userPresence ? .deviceOwnerAuthentication : .deviceOwnerAuthenticationWithBiometrics
    }

    var flags: SecAccessControlCreateFlags {
        self == .userPresence ? .userPresence : .biometryCurrentSet
    }
}

// A fresh context belongs to one foreground session. Only authorize() may
// present UI. Once published to store callbacks its only mutation is invalidate().
final class ProtectedKeychain: CredentialStore, @unchecked Sendable {
    private let context = LAContext()
    private let item: KeychainStore
    private let marker: KeychainStore
    private let policy: UnlockPolicy
    private enum State { case locked, authorized, retired }
    private let state = Mutex(State.locked)

    init(settings: Account.Settings, slot: String, policy: UnlockPolicy) throws {
        self.policy = policy
        let namespace = "protected.v1.\(policy.rawValue)"
        item = try KeychainStore(settings: settings, slot: slot, namespace: namespace)
        marker = try KeychainStore(settings: settings, slot: slot, namespace: namespace + ".exists")
    }

    func invalidate() {
        state.withLock { $0 = .retired }
        context.invalidate()
    }

    static func failure(_ code: LAError.Code, previouslySaved: Bool) -> any Error {
        switch code {
        case .userCancel, .appCancel, .systemCancel: return CancellationError()
        case .passcodeNotSet, .biometryNotEnrolled:
            return previouslySaved ? WendyClientError.invalidated : WendyClientError.unlockUnavailable
        case .biometryNotAvailable: return WendyClientError.unlockUnavailable
        default: return WendyClientError.locked
        }
    }

    // The caller must check foreground state immediately before invoking this.
    @MainActor func authorize(reason: String) async throws {
        try Task.checkCancellation()
        guard !reason.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else { throw WendyClientError.invalid }
        do {
            var error: NSError?
            guard context.canEvaluatePolicy(policy.policy, error: &error) else {
                if let error { throw error }
                throw WendyClientError.unlockUnavailable
            }
            #if os(iOS)
            if context.biometryType == .faceID,
               (Bundle.main.object(forInfoDictionaryKey: "NSFaceIDUsageDescription") as? String ?? "").isEmpty {
                throw WendyClientError.unlockUnavailable
            }
            #endif
            if policy == .biometryCurrentSet { context.localizedFallbackTitle = "" }
            guard try await context.evaluatePolicy(policy.policy, localizedReason: reason) else {
                throw WendyClientError.locked
            }
            try Task.checkCancellation()
            context.interactionNotAllowed = true
            try state.withLock {
                guard $0 == .locked else { throw CancellationError() }
                $0 = .authorized
            }
            // Keep local access failures distinct from missing Cloud credentials
            // before the native account's synchronous store callbacks take over.
            _ = try await Task.detached { try self.load() != nil }.value
        } catch let error as LAError {
            try Task.checkCancellation()
            guard error.code == .biometryNotEnrolled || error.code == .passcodeNotSet else {
                throw Self.failure(error.code, previouslySaved: false)
            }
            let exists = try await Task.detached { try self.marker.load() != nil }.value
            throw Self.failure(error.code, previouslySaved: exists)
        }
    }

    private func query() throws -> [String: Any] {
        guard state.withLock({ $0 == .authorized }) else { throw WendyClientError.locked }
        var query = item.query
        query[kSecUseAuthenticationContext as String] = context
        return query
    }

    private func check(_ status: OSStatus) throws {
        switch status {
        case errSecSuccess: return
        case errSecInteractionNotAllowed, errSecAuthFailed: throw WendyClientError.locked
        case errSecUserCanceled: throw CancellationError()
        default: throw WendyClientError.storage
        }
    }

    static func checkMissing(previouslySaved: Bool) throws {
        // Keychain reports invalidated current-set items as missing. Never
        // interpret that as permission to silently start a fresh login.
        if previouslySaved { throw WendyClientError.invalidated }
    }

    func load() throws -> Data? {
        var query = try query()
        query[kSecReturnData as String] = true
        var value: CFTypeRef?
        let status = SecItemCopyMatching(query as CFDictionary, &value)
        if status == errSecItemNotFound {
            try Self.checkMissing(previouslySaved: marker.load() != nil)
            return nil
        }
        try check(status)
        guard let bytes = value as? Data else { throw WendyClientError.storage }
        return bytes
    }

    func save(_ record: Data) throws {
        var query = try query()
        let values = [kSecValueData as String: record]
        let status = SecItemUpdate(query as CFDictionary, values as CFDictionary)
        if status != errSecItemNotFound {
            try check(status)
            return
        }
        try Self.checkMissing(previouslySaved: marker.load() != nil)
        guard let access = SecAccessControlCreateWithFlags(
            nil, kSecAttrAccessibleWhenPasscodeSetThisDeviceOnly, policy.flags, nil
        ) else { throw WendyClientError.unlockUnavailable }
        // Persist only a non-secret existence bit before the first add. A
        // partial write fails closed, even if the protected item disappears.
        try marker.save(Data([1]))
        query[kSecAttrAccessControl as String] = access
        query[kSecValueData as String] = record
        try check(SecItemAdd(query as CFDictionary, nil))
    }

    func clear() throws {
        let status = SecItemDelete(try query() as CFDictionary)
        if status != errSecItemNotFound { try check(status) }
        try marker.clear()
    }
}
