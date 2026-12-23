import Foundation
import XCTest
import Synchronization
import WendyCamera

final class AccountTests: XCTestCase {
    private var settings: Account.Settings {
        Account.Settings(
            authBase: "https://identity.example.invalid", clientID: "orchard",
            identityResource: "https://pki.example.invalid/identity",
            identityEndpoint: "https://identity.example.invalid/v1/identity/certificate",
            cloudResource: "https://cloud.example.invalid/api", cloudGRPC: "api.example.invalid:443",
            relayIssuer: "https://api.example.invalid")
    }

    @MainActor func testOfflineLoginLifecycle() async throws {
        let account = try await Account(settings: settings)
        defer { account.close() }
        let redirect = try XCTUnwrap(URL(string: "https://orchard.example.invalid/auth/callback"))
        let url = try await account.begin(email: "", redirect: redirect)
        XCTAssertEqual(url.host, "identity.example.invalid")
        XCTAssertEqual(url.path, "/authorize")
        try await account.cancelLogin()
        do {
            _ = try await account.complete(callback: redirect)
            XCTFail("Cancelled login should reject completion")
        } catch is CameraError {}
        _ = try await account.begin(email: "", redirect: redirect)
        try await account.cancelLogin()
        try await account.signOut()
        do {
            _ = try await account.connect(asset: "camera")
            XCTFail("Signed out account should require login")
        } catch CameraError.signIn {}
        account.close()
        do {
            _ = try await account.begin(email: "", redirect: redirect)
            XCTFail("Closed account should reject login")
        } catch CameraError.closed {}
    }

    @MainActor func testBrowserDismissalReleasesPendingAttempt() async throws {
        let account = try await Account(settings: settings)
        defer { account.close() }
        let redirect = try XCTUnwrap(URL(string: "https://orchard.example.invalid/auth/callback"))
        for _ in 0..<2 {
            do {
                _ = try await account.signIn(redirect: redirect) { url in
                    XCTAssertEqual(url.host, "identity.example.invalid")
                    throw CancellationError()
                }
                XCTFail("Browser dismissal should cancel sign-in")
            } catch is CancellationError {}
        }
    }

    @MainActor func testRejectedAndReplayedCallbacksAllowRetry() async throws {
        let account = try await Account(settings: settings)
        defer { account.close() }
        let redirect = try XCTUnwrap(URL(string: "https://orchard.example.invalid/auth/callback"))
        func state(_ url: URL) throws -> String {
            let query = URLComponents(url: url, resolvingAgainstBaseURL: false)?.queryItems
            return try XCTUnwrap(query?.first { $0.name == "state" }?.value)
        }
        let first = try await account.begin(email: "", redirect: redirect)
        let stale = try state(first)
        try await account.cancelLogin()
        let base = redirect.absoluteString
        let reply = "code=unused&iss=https://identity.example.invalid/realms/test"
        let callbacks: [(String) -> String] = [
            { "\(base)?state=\($0)&error=access_denied" },
            { "https://other.example.invalid/auth/callback?state=\($0)&\(reply)" },
            { _ in "\(base)?state=\(stale)&\(reply)" },
            { "\(base)?state=\($0)&%73tate=again&\(reply)" },
        ]
        for callback in callbacks {
            do {
                _ = try await account.signIn(redirect: redirect) { authorization in
                    let current = try state(authorization)
                    XCTAssertNotEqual(current, stale)
                    return try XCTUnwrap(URL(string: callback(current)))
                }
                XCTFail("Accepted a rejected callback")
            } catch CameraError.invalid {}
        }
        _ = try await account.begin(email: "", redirect: redirect)
        try await account.cancelLogin()
    }

    private final class Store: CredentialStore {
        let loads = Mutex(0)
        let clears = Mutex(0)
        let unavailable = Mutex(false)
        func load() throws -> Data? {
            loads.withLock { $0 += 1 }
            if unavailable.withLock({ $0 }) { throw CameraError.storage }
            return nil
        }
        func save(_ record: Data) throws { throw CameraError.storage }
        func clear() throws { clears.withLock { $0 += 1 } }
    }

    @MainActor func testStoreLifetimeAndErrors() async throws {
        var store: Store? = Store()
        let retained = { [weak store] in store }
        let account = try await Account(settings: settings, store: store)
        defer { account.close() }
        store = nil
        XCTAssertNotNil(retained())
        do {
            _ = try await account.restore()
            XCTFail("No session was saved")
        } catch CameraError.signIn {}
        XCTAssertEqual(retained()?.loads.withLock { $0 }, 1)
        do {
            _ = try await account.assets(onlineOnly: true)
            XCTFail("Access requires a session")
        } catch CameraError.signIn {}
        try await account.signOut()
        XCTAssertEqual(retained()?.clears.withLock { $0 }, 1)
        retained()?.unavailable.withLock { $0 = true }
        do {
            _ = try await account.restore()
            XCTFail("Storage errors should propagate")
        } catch CameraError.storage {}
        account.close()
        XCTAssertNil(retained())
    }

    #if os(iOS) && !targetEnvironment(simulator)
    // An on-device test host has a signed keychain access group.
    func testKeychainRoundTrip() throws {
        let slot = UUID().uuidString
        let store = try KeychainStore(settings: settings, slot: slot)
        defer { try? store.clear() }
        XCTAssertNil(try store.load())
        try store.save(Data([1]))
        try store.save(Data([2]))
        let sameSlot = try KeychainStore(settings: settings, slot: slot)
        XCTAssertEqual(try sameSlot.load(), Data([2]))
        XCTAssertNil(try KeychainStore(settings: settings, slot: slot + "-other").load())
        try sameSlot.clear()
        XCTAssertNil(try store.load())
    }
    #endif
}
