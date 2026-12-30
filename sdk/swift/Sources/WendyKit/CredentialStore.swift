import Foundation
import Security
import LocalAuthentication
#if WENDY_SDK
internal import CWendyHost
#else
internal import WendyNative
#endif

/// Persists a private login record for a single deployment and account.
///
/// The SDK invokes these synchronous callbacks off the main actor. Complete
/// each write before returning, protect the bytes at rest and never log them.
/// Throw on failure. Do not call back into the account from a store operation.
///
/// Use ``KeychainStore`` for device-only storage on Apple platforms.
public protocol CredentialStore: Sendable {
    /// Reads the latest saved login.
    ///
    /// - Returns: The opaque record previously saved, or `nil` if absent.
    /// - Throws: A storage error if reading the record fails.
    func load() throws -> Data?
    /// Commits the latest record before the SDK continues renewal.
    ///
    /// - Parameter record: Opaque credential bytes to preserve exactly.
    /// - Throws: A storage error if the new record could not be committed.
    func save(_ record: Data) throws
    /// Deletes the record, succeeding when already absent.
    ///
    /// - Throws: A storage error if deletion fails.
    func clear() throws
}

/// Stores one login in the data protection Keychain while the device is unlocked.
///
/// Items are device-only. The SDK isolates deployments by their settings.
/// Choose a stable, distinct slot for each operator within a deployment.
///
/// ```swift
/// let store = try KeychainStore(settings: settings, slot: "primary")
/// let account = try await Account(settings: settings, store: store)
/// ```
public struct KeychainStore: CredentialStore {
    private let service: String
    private let slot: String

    /// Selects a Keychain item without reading it.
    ///
    /// - Parameters:
    ///   - settings: The deployment settings passed to the associated account.
    ///   - slot: A nonempty app-defined identifier for this operator.
    /// - Throws: ``WendyClientError/invalid`` for an empty slot.
    public init(settings: Account.Settings, slot: String) throws {
        try self.init(settings: settings, slot: slot, namespace: "v1")
    }

    init(settings: Account.Settings, slot: String, namespace: String) throws {
        guard !slot.isEmpty else { throw WendyClientError.invalid }
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.sortedKeys]
        let deployment = try encoder.encode(settings).base64EncodedString()
        service = "dev.wendy.camera.\(namespace)." + deployment
        self.slot = slot
    }

    var query: [String: Any] {
        let context = LAContext()
        context.interactionNotAllowed = true
        return [
            kSecUseAuthenticationContext as String: context,
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: service,
            kSecAttrAccount as String: slot,
            kSecUseDataProtectionKeychain as String: true
        ]
    }

    /// Reads this slot's credential record.
    ///
    /// - Returns: The saved bytes or `nil` for an unused slot.
    /// - Throws: ``WendyClientError/storage`` when Keychain access fails.
    public func load() throws -> Data? {
        var request = query
        request[kSecReturnData as String] = true
        var value: CFTypeRef?
        let status = SecItemCopyMatching(request as CFDictionary, &value)
        if status == errSecItemNotFound { return nil }
        guard status == errSecSuccess, let data = value as? Data else { throw WendyClientError.storage }
        return data
    }

    /// Creates or replaces the login in this slot.
    ///
    /// - Parameter record: The unmodified record supplied by the account.
    /// - Throws: ``WendyClientError/storage`` if the write fails.
    public func save(_ record: Data) throws {
        let values: [String: Any] = [
            kSecValueData as String: record,
            kSecAttrAccessible as String: kSecAttrAccessibleWhenUnlockedThisDeviceOnly
        ]
        var status = SecItemUpdate(query as CFDictionary, values as CFDictionary)
        if status == errSecItemNotFound {
            let item = query.merging(values) { _, new in new }
            status = SecItemAdd(item as CFDictionary, nil)
        }
        guard status == errSecSuccess else { throw WendyClientError.storage }
    }

    /// Removes this slot's item if present.
    ///
    /// - Throws: ``WendyClientError/storage`` if Keychain deletion fails.
    public func clear() throws {
        let status = SecItemDelete(query as CFDictionary)
        guard status == errSecSuccess || status == errSecItemNotFound else { throw WendyClientError.storage }
    }
}

final class StoreBox {
    let store: any CredentialStore
    init(_ store: any CredentialStore) { self.store = store }

    private static func value(_ raw: UnsafeMutableRawPointer) -> any CredentialStore {
        Unmanaged<StoreBox>.fromOpaque(raw).takeUnretainedValue().store
    }

    // Go owns the retained box until the final in-flight callback has returned.
    func retainedCallbacks() -> WendyCredentialStore {
        WendyCredentialStore(
            context: Unmanaged.passRetained(self).toOpaque(),
            load: { raw, data, length in
                guard let raw, let data, let length else { return 1 }
                data.pointee = nil
                length.pointee = 0
                do {
                    guard let bytes = try StoreBox.value(raw).load() else { return 0 }
                    guard !bytes.isEmpty, bytes.count <= 1 << 20, let buffer = malloc(bytes.count) else { return 1 }
                    bytes.copyBytes(to: buffer.assumingMemoryBound(to: UInt8.self), count: bytes.count)
                    data.pointee = buffer
                    length.pointee = bytes.count
                    return 0
                } catch { return 1 }
            },
            save: { raw, data, length in
                guard let raw, let data, length > 0 else { return 1 }
                do {
                    try StoreBox.value(raw).save(Data(bytes: data, count: length))
                    return 0
                } catch { return 1 }
            },
            clear: { raw in
                guard let raw else { return 1 }
                do {
                    try StoreBox.value(raw).clear()
                    return 0
                } catch { return 1 }
            },
            release: { raw in
                if let raw { Unmanaged<StoreBox>.fromOpaque(raw).release() }
            })
    }
}
