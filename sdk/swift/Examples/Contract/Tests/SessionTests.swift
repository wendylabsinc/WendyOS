import Combine
import Foundation
import Observation
import Synchronization
#if DEBUG
@testable import WendyKit
#else
import WendyKit
#endif
import XCTest

final class SessionTests: XCTestCase {
    private var settings: Account.Settings {
        Account.Settings(
            authBase: "https://identity.example.invalid", clientID: "orchard",
            identityResource: "https://pki.example.invalid/identity",
            identityEndpoint: "https://identity.example.invalid/v1/identity/certificate",
            cloudResource: "https://cloud.example.invalid/api", cloudGRPC: "api.example.invalid:443",
            relayIssuer: "https://api.example.invalid")
    }

    @MainActor func testSnapshotsAndIndependentConnections() async throws {
        let session = WendyClient()
        let other = WendyClient()
        defer { session.close(); other.close() }
        let changed = Mutex(false)
        withObservationTracking {
            _ = session.snapshot
        } onChange: {
            changed.withLock { $0 = true }
        }

        var activities: [WendyClient.Activity?] = []
        let subscription = session.publisher.sink { activities.append($0.activity) }
        defer { subscription.cancel() }
        try await session.connect(tenant: "fixture", asset: "a", login: Data([1]))
        XCTAssertTrue(changed.withLock { $0 })
        XCTAssertEqual(activities, [nil, .connecting(assetID: "a"), nil])
        let connection = try XCTUnwrap(session.snapshot.connection)
        XCTAssertTrue(connection.cameras.isEmpty)
        let apps = try await connection.device.apps()
        XCTAssertEqual(apps.first?.id, "sample")

        var replayed: WendyClient.Snapshot?
        let late = session.publisher.sink { replayed = $0 }
        XCTAssertEqual(replayed?.connection?.assetID, "a")
        late.cancel()

        try await session.refreshCameras()
        XCTAssertEqual(session.snapshot.connection?.cameras.map(\.id), ["front", "loss", "auth"])
        XCTAssertEqual(Array(activities.suffix(2)), [.refreshingCameras, nil])
        try await other.connect(tenant: "fixture", asset: "b", login: Data([2]))
        session.disconnect()
        XCTAssertNil(session.snapshot.connection)
        do {
            _ = try await connection.device.cameras()
            XCTFail("Disconnect should close the session-owned device")
        } catch WendyClientError.closed {}
        try await other.refreshCameras()
        XCTAssertEqual(other.snapshot.connection?.assetID, "b")
    }

    @MainActor func testExpiredAccountClearsStaleData() async throws {
        let session = WendyClient()
        defer { session.close() }
        // Report a profile without installing credentials to force the next
        // inventory call down the same path as a revoked session.
        let profile = try JSONDecoder().decode(Account.Profile.self, from: Data(#"{"tenant":"first"}"#.utf8))
        try await session.authenticate(settings: settings) { _ in profile }
        XCTAssertEqual(session.snapshot.profile, profile)
        do {
            try await session.refreshAssets(onlineOnly: true)
            XCTFail("Missing credentials should force sign-in")
        } catch WendyClientError.signIn {}
        XCTAssertEqual(session.snapshot.error, .signIn)
        XCTAssertNil(session.snapshot.profile)
        XCTAssertNil(session.snapshot.assets)
        XCTAssertNil(session.snapshot.activity)
        try await session.authenticate(settings: settings) { _ in profile }
        try await session.signOut()
        XCTAssertNil(session.snapshot.profile)
        XCTAssertNil(session.snapshot.error)
    }

    @MainActor func testReplacementDiscardsLateBrowserResult() async throws {
        let session = WendyClient()
        defer { session.close() }
        let old = try JSONDecoder().decode(Account.Profile.self, from: Data(#"{"tenant":"old"}"#.utf8))
        let new = try JSONDecoder().decode(Account.Profile.self, from: Data(#"{"tenant":"new"}"#.utf8))
        let (entered, ready) = AsyncStream.makeStream(of: Void.self)
        var resume: CheckedContinuation<Void, Never>?
        let settings = settings
        let first = Task {
            defer { ready.finish() }
            try await session.authenticate(settings: settings) { _ in
                await withCheckedContinuation { continuation in
                    resume = continuation
                    ready.finish()
                }
                return old
            }
        }
        for await _ in entered {}
        XCTAssertEqual(session.snapshot.activity, .authenticating)
        try await session.authenticate(settings: settings) { _ in new }
        resume?.resume()
        do {
            try await first.value
            XCTFail("The older operation must be cancelled")
        } catch is CancellationError {}
        XCTAssertEqual(session.snapshot.profile, new)
        XCTAssertNil(session.snapshot.error)
    }

    @MainActor func testCallerAndExplicitCancellationReachBrowser() async throws {
        let session = WendyClient()
        defer { session.close() }
        let settings = settings
        let redirect = try XCTUnwrap(URL(string: "https://orchard.example.invalid/auth/callback"))
        for cancelCaller in [true, false] {
            let (entered, ready) = AsyncStream.makeStream(of: Void.self)
            var presenterCancelled = false
            let task = Task {
                defer { ready.finish() }
                try await session.authenticate(settings: settings) { account in
                    try await account.signIn(redirect: redirect) { _ in
                        ready.finish()
                        do { try await Task.sleep(for: .seconds(5)) }
                        catch is CancellationError {
                            presenterCancelled = true
                            throw CancellationError()
                        }
                        return redirect
                    }
                }
            }
            for await _ in entered {}
            if cancelCaller { task.cancel() } else { session.cancel() }
            do {
                try await task.value
                XCTFail("The browser should have been cancelled")
            } catch is CancellationError {}
            XCTAssertTrue(presenterCancelled)
            XCTAssertNil(session.snapshot.activity)
            XCTAssertNil(session.snapshot.error)
            XCTAssertNil(session.snapshot.profile)
        }
    }

    private final class RetryStore: CredentialStore {
        let attempts = Mutex(0)
        func load() throws -> Data? { Data([1]) }
        func save(_ record: Data) throws { XCTFail("Unexpected credential write") }
        func clear() throws {
            let count = attempts.withLock { $0 += 1; return $0 }
            if count == 1 { throw WendyClientError.storage }
        }
    }

    @MainActor func testFailedDeletionCanRetryWithoutRestoringPrivateContent() async throws {
        let session = WendyClient()
        defer { session.close() }
        let store = RetryStore()
        let profile = try JSONDecoder().decode(Account.Profile.self, from: Data(#"{"tenant":"test"}"#.utf8))
        try await session.authenticate(settings: settings, store: store) { _ in profile }
        do { try await session.signOut(); XCTFail("Expected deletion failure") }
        catch WendyClientError.storage {}
        XCTAssertNil(session.snapshot.profile)
        XCTAssertTrue(session.snapshot.signOutPending)
        do { try await session.refreshAssets(); XCTFail("Reused the old account") }
        catch WendyClientError.signIn {}
        try await session.signOut()
        XCTAssertFalse(session.snapshot.signOutPending)
        XCTAssertNil(session.snapshot.error)
        XCTAssertEqual(store.attempts.withLock { $0 }, 2)
        do { try await session.signOut(); XCTFail("Retained deleted login") }
        catch WendyClientError.signIn {}
    }

    // Model a store that is still deleting credentials when a view disappears.
    private final class SlowStore: CredentialStore {
        let clearing = AsyncStream.makeStream(of: Void.self)
        let resume = DispatchSemaphore(value: 0)
        func load() throws -> Data? { nil }
        func save(_ record: Data) throws {}
        func clear() throws {
            clearing.continuation.finish()
            guard resume.wait(timeout: .now() + 5) == .success else { throw WendyClientError.storage }
        }
    }

    @MainActor func testCloseDuringSignOutProtectsNextLogin() async throws {
        let session = WendyClient()
        defer { session.close() }
        let store = SlowStore()
        let profile = try JSONDecoder().decode(Account.Profile.self, from: Data(#"{"tenant":"test"}"#.utf8))
        try await session.authenticate(settings: settings, store: store) { _ in profile }
        #if DEBUG
        try await session.connect(assetID: "blocked") {
            try await Device.connect(tenant: "fixture", asset: "blocked", login: Data([1]))
        }
        let device = try XCTUnwrap(session.snapshot.connection?.device)
        let stream = try await device.open("front")
        defer { stream.close() }
        _ = try await stream.next()
        #endif
        let signOut = Task {
            defer { store.clearing.continuation.finish() }
            try await session.signOut()
        }
        for await _ in store.clearing.stream {}
        #if DEBUG
        XCTAssertNil(session.snapshot.connection)
        do {
            _ = try await device.cameras()
            XCTFail("Sign-out left the previous operator's device open")
        } catch WendyClientError.closed {}
        #endif
        session.close()
        XCTAssertEqual(session.snapshot.activity, .signingOut)
        XCTAssertNil(session.snapshot.profile)
        do {
            try await session.authenticate(settings: settings, store: store) { _ in profile }
            XCTFail("A previous deletion could erase the replacement credentials")
        } catch WendyClientError.invalid {}
        store.resume.signal()
        do {
            try await signOut.value
            XCTFail("Close requested cancellation")
        } catch is CancellationError {}
        XCTAssertNil(session.snapshot.activity)
        let next = try JSONDecoder().decode(Account.Profile.self, from: Data(#"{"tenant":"next"}"#.utf8))
        try await session.authenticate(settings: settings, store: store) { _ in next }
        XCTAssertEqual(session.snapshot.profile, next)
    }

    @MainActor func testReentrantCleanupOnlyPublishesChanges() async throws {
        let session = WendyClient()
        for cleanup in [session.disconnect, session.close] {
            try await session.connect(tenant: "fixture", asset: "a", login: Data([1]))
            var deliveries = 0
            let observer = session.publisher.sink { state in
                guard state.connection == nil else { return }
                deliveries += 1
                // Bound this callback so a regression fails rather than hanging.
                if deliveries < 4 { cleanup() }
            }
            cleanup()
            observer.cancel()
            XCTAssertEqual(deliveries, 1)
        }
    }

    @MainActor func testCloseDuringConnectPreventsResurrection() async throws {
        let session = WendyClient()
        let subscription = session.publisher.sink { snapshot in
            if case .connecting = snapshot.activity { session.close() }
        }
        var seen: [WendyClient.Activity?] = []
        let observer = session.publisher.sink { seen.append($0.activity) }
        defer { subscription.cancel(); observer.cancel() }
        do {
            try await session.connect(tenant: "fixture", asset: "a", login: Data([1]))
            XCTFail("Close should supersede connection setup")
        } catch is CancellationError {}
        XCTAssertNil(session.snapshot.connection)
        XCTAssertNil(session.snapshot.activity)
        XCTAssertNil(session.snapshot.error)
        XCTAssertEqual(seen, [nil, .connecting(assetID: "a"), nil])
        subscription.cancel()
        try await session.connect(tenant: "fixture", asset: "b", login: Data([2]))
        XCTAssertEqual(session.snapshot.connection?.assetID, "b")
        session.close()
    }
}
