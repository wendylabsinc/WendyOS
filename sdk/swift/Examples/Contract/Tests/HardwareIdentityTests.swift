import CryptoKit
import Foundation
import Synchronization
import XCTest
#if DEBUG
@testable import WendyKit
#else
import WendyKit
#endif

final class HardwareIdentityTests: XCTestCase {
    private struct UnexpectedWrite: Error {}
    private final class Store: CredentialStore {
        let mutations = Mutex(0)
        func load() throws -> Data? { nil }
        func save(_ record: Data) throws {
            mutations.withLock { $0 += 1 }
            throw UnexpectedWrite()
        }
        func clear() throws {
            mutations.withLock { $0 += 1 }
            throw UnexpectedWrite()
        }
    }

    private var settings: Account.Settings {
        Account.Settings(
            authBase: "https://auth.example.invalid", clientID: "demo",
            identityResource: "https://pki.example.invalid/identity",
            identityEndpoint: "https://identity.example.invalid/v1/identity/certificate",
            cloudResource: "https://cloud.example.invalid/api", cloudGRPC: "api.example.invalid:443",
            relayIssuer: "https://api.example.invalid")
    }

    @MainActor func testRequiredIdentityHasNoFallback() async throws {
        let store = Store()
        defer { XCTAssertEqual(store.mutations.withLock { $0 }, 0) }
        let supported: Bool
        #if targetEnvironment(simulator) || compiler(<6.2)
        supported = false
        #else
        if #available(macOS 26, iOS 26, *) { supported = SecureEnclave.isAvailable }
        else { supported = false }
        #endif
        do {
            let account = try await Account(settings: settings, store: store, identity: .secureEnclave)
            defer { account.close() }
            XCTAssertTrue(supported)
            do {
                _ = try await account.restore()
                XCTFail("An empty slot cannot restore a login")
            } catch WendyClientError.signIn {}
            // Empty email constructs the URL locally. Cancel before opening any browser.
            let redirect = try XCTUnwrap(URL(string: "https://app.example.invalid/auth/callback"))
            let attempt = try await account.begin(email: "", redirect: redirect)
            try await account.cancelLogin(attempt)
        } catch WendyClientError.hardwareUnavailable {
            XCTAssertFalse(supported)
        }
    }

    #if DEBUG
    @MainActor func testHardwareRequirementPrecedesForegroundAuthorization() async throws {
        let session = WendyClient()
        let store = Store()
        var authorizations = 0
        let access = ForegroundUnlock(active: { true }, authorize: {
            authorizations += 1
            throw CancellationError()
        }, invalidate: {})
        do {
            try await session.unlock(settings: settings, store: store, access: access,
                                     identity: .secureEnclave) { _ in
                XCTFail("A cancelled unlock must not start a login")
                throw WendyClientError.failed
            }
            XCTFail("Expected a failed or cancelled unlock")
        } catch WendyClientError.hardwareUnavailable {
            XCTAssertFalse(EnclaveSigner.isAvailable)
            XCTAssertEqual(authorizations, 0)
        } catch is CancellationError {
            XCTAssertTrue(EnclaveSigner.isAvailable)
            XCTAssertEqual(authorizations, 1)
        }
        XCTAssertNil(session.snapshot.profile)
        XCTAssertEqual(store.mutations.withLock { $0 }, 0)
    }
    #endif

    #if DEBUG && compiler(>=6.2) && !targetEnvironment(simulator)
    func testDisposableSignerRoundTrip() throws {
        guard #available(macOS 26, iOS 26, *), EnclaveSigner.isAvailable else {
            throw XCTSkip("Requires Secure Enclave ML-DSA-65 support")
        }
        let callbacks = EnclaveSigner.callbacks()
        var reference: UnsafeMutableRawPointer?
        var length = 0
        var publicBytes = Data(count: 1952)
        let created = publicBytes.withUnsafeMutableBytes {
            callbacks.create(&reference, &length, $0.baseAddress, $0.count)
        }
        XCTAssertEqual(created, 0)
        let bytes = try XCTUnwrap(reference)
        defer { free(bytes) }
        var restored = Data(count: publicBytes.count)
        let result = restored.withUnsafeMutableBytes {
            callbacks.restore(bytes, length, $0.baseAddress, $0.count)
        }
        XCTAssertEqual(result, 0)
        XCTAssertEqual(publicBytes, restored)
        let key = try MLDSA65.PublicKey(rawRepresentation: restored)
        for message in [Data(), Data("disposable signing test".utf8)] {
            var signature = Data(count: 3309)
            let status = signature.withUnsafeMutableBytes { output in
                message.withUnsafeBytes { input in
                    callbacks.sign(bytes, length, input.isEmpty ? nil : input.baseAddress,
                                   input.count, output.baseAddress, output.count)
                }
            }
            XCTAssertEqual(status, 0)
            XCTAssertTrue(key.isValidSignature(signature, for: message))
        }
        XCTAssertNotEqual(callbacks.restore(nil, 0, nil, 0), 0)
    }
    #endif
}
