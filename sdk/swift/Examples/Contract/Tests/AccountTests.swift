import Foundation
import XCTest
import Synchronization
#if DEBUG
@testable import WendyKit
#else
import WendyKit
#endif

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
        let first = try await account.begin(email: "", redirect: redirect)
        XCTAssertEqual(first.url.host, "identity.example.invalid")
        XCTAssertEqual(first.url.path, "/authorize")
        try await account.cancelLogin(first)
        do {
            _ = try await account.complete(first, callback: redirect)
            XCTFail("Cancelled login should reject completion")
        } catch is WendyClientError {}
        let second = try await account.begin(email: "", redirect: redirect)
        try await account.cancelLogin(first)
        do {
            _ = try await account.complete(first, callback: redirect)
            XCTFail("A stale callback must leave the current attempt intact")
        } catch WendyClientError.closed {}
        do {
            _ = try await account.complete(second, callback: redirect)
            XCTFail("Expected callback validation for the current attempt")
        } catch WendyClientError.invalid {}
        try await account.signOut()
        do {
            _ = try await account.connect(asset: "camera")
            XCTFail("Signed out account should require login")
        } catch WendyClientError.signIn {}
        account.close()
        do {
            _ = try await account.begin(email: "", redirect: redirect)
            XCTFail("Closed account should reject login")
        } catch WendyClientError.closed {}
    }

    #if DEBUG
    @MainActor func testDroppedBeginOnlyDiscardsItsOwnAttempt() async throws {
        let reply = try await Request(op: "account", settings: settings).run()
        let handle = try XCTUnwrap(reply.handle)
        defer { Request.close(handle) }
        let redirect = try XCTUnwrap(URL(string: "https://orchard.example.invalid/auth/callback"))
        let begin = Request(op: "begin", handle: handle, email: "", redirect: redirect)
        let first = try await begin.run()
        let cancelled = Task {
            withUnsafeCurrentTask { $0?.cancel() }
            await begin.discard(first)
        }
        await cancelled.value
        let second = try await begin.run()
        XCTAssertNotEqual(first.attempt, second.attempt)
        await begin.discard(first)
        do {
            _ = try await begin.run()
            XCTFail("Late cleanup discarded the newer login")
        } catch WendyClientError.invalid {}
        await begin.discard(second)
    }
    #endif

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
        let stale = try state(first.url)
        try await account.cancelLogin(first)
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
            } catch WendyClientError.invalid {}
        }
        let second = try await account.begin(email: "", redirect: redirect)
        try await account.cancelLogin(second)
    }

    @MainActor func testSignOutDeletesLocalRecordEvenIfIssuerIsUnavailable() async throws {
        let store = Store()
        // A synthetic saved slot for a reserved, unreachable issuer.
        let record = #"{"version":1,"issuer":"https://identity.example.invalid/realms/test","tokens":{"refresh_token":"unused"}}"#
        store.record.withLock { $0 = Data(record.utf8) }
        let account = try await Account(settings: settings, store: store)
        defer { account.close() }
        try await account.signOut()
        XCTAssertNil(try store.load())
        XCTAssertEqual(store.clears.withLock { $0 }, 1)
    }

    private final class Store: CredentialStore {
        let record = Mutex<Data?>(nil)
        let loads = Mutex(0)
        let clears = Mutex(0)
        let unavailable = Mutex(false)
        func load() throws -> Data? {
            loads.withLock { $0 += 1 }
            if unavailable.withLock({ $0 }) { throw WendyClientError.storage }
            return record.withLock { $0 }
        }
        func save(_ record: Data) throws { throw WendyClientError.storage }
        func clear() throws {
            clears.withLock { $0 += 1 }
            record.withLock { $0 = nil }
        }
    }

    @MainActor func testOnlyExplicitSignOutClearsReadableDamage() async throws {
        let store = Store()
        let account = try await Account(settings: settings, store: store)
        defer { account.close() }
        let redirect = try XCTUnwrap(URL(string: "https://orchard.example/auth/callback"))
        store.record.withLock { $0 = Data([1]) }
        do { _ = try await account.restore(); XCTFail("Restored a damaged login") }
        catch WendyClientError.signIn {}
        do { _ = try await account.begin(email: "", redirect: redirect); XCTFail("Overwrote damage") }
        catch WendyClientError.storage {}
        XCTAssertEqual(try store.load(), Data([1]))
        store.unavailable.withLock { $0 = true }
        do { try await account.signOut(); XCTFail("Cleared while locked") }
        catch WendyClientError.storage {}
        store.unavailable.withLock { $0 = false }
        XCTAssertEqual(store.clears.withLock { $0 }, 0)
        try await account.signOut()
        XCTAssertNil(try store.load())
        let attempt = try await account.begin(email: "", redirect: redirect)
        withExtendedLifetime(attempt) {}
        let foreign = Data(#"{"version":3}"#.utf8)
        store.record.withLock { $0 = foreign }
        do { try await account.signOut(); XCTFail("Cleared another key policy") }
        catch WendyClientError.storage {}
        XCTAssertEqual(try store.load(), foreign)
        XCTAssertEqual(store.clears.withLock { $0 }, 1)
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
        } catch WendyClientError.signIn {}
        XCTAssertEqual(retained()?.loads.withLock { $0 }, 1)
        do {
            _ = try await account.assets(onlineOnly: true)
            XCTFail("Access requires a session")
        } catch WendyClientError.signIn {}
        try await account.signOut()
        XCTAssertEqual(retained()?.clears.withLock { $0 }, 1)
        retained()?.unavailable.withLock { $0 = true }
        do {
            _ = try await account.restore()
            XCTFail("Storage errors should propagate")
        } catch WendyClientError.storage {}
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
