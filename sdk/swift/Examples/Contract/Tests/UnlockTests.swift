#if DEBUG
import Foundation
import LocalAuthentication
import Synchronization
import XCTest
@testable import WendyKit

// No real credentials, system prompts or biometric enrollment changes.
final class UnlockTests: XCTestCase {
    private var settings: Account.Settings {
        Account.Settings(
            authBase: "https://identity.example.invalid", clientID: "viewer",
            identityResource: "https://pki.example.invalid/identity",
            identityEndpoint: "https://identity.example.invalid/v1/identity/certificate",
            cloudResource: "https://cloud.example.invalid/api", cloudGRPC: "api.example.invalid:443",
            relayIssuer: "https://api.example.invalid")
    }

    private func profile() throws -> Account.Profile {
        try JSONDecoder().decode(Account.Profile.self, from: Data(#"{"tenant":"test"}"#.utf8))
    }

    func testLockedStoreCannotReadWriteOrDelete() throws {
        for policy in [UnlockPolicy.userPresence, .biometryCurrentSet] {
            let store = try ProtectedKeychain(settings: settings, slot: UUID().uuidString, policy: policy)
            XCTAssertThrowsError(try store.load()) { XCTAssertEqual($0 as? WendyClientError, .locked) }
            XCTAssertThrowsError(try store.save(Data([1]))) { XCTAssertEqual($0 as? WendyClientError, .locked) }
            XCTAssertThrowsError(try store.clear()) { XCTAssertEqual($0 as? WendyClientError, .locked) }
            store.invalidate()
            XCTAssertThrowsError(try store.load()) { XCTAssertEqual($0 as? WendyClientError, .locked) }
        }
        XCTAssertThrowsError(try ProtectedKeychain(settings: settings, slot: "", policy: .userPresence))
    }

    func testEnrollmentChangeDiffersFromMissingLogin() throws {
        XCTAssertEqual(UnlockPolicy.userPresence.policy, .deviceOwnerAuthentication)
        XCTAssertEqual(UnlockPolicy.userPresence.flags, .userPresence)
        XCTAssertEqual(UnlockPolicy.biometryCurrentSet.policy, .deviceOwnerAuthenticationWithBiometrics)
        XCTAssertEqual(UnlockPolicy.biometryCurrentSet.flags, .biometryCurrentSet)
        XCTAssertNoThrow(try ProtectedKeychain.checkMissing(previouslySaved: false))
        XCTAssertThrowsError(try ProtectedKeychain.checkMissing(previouslySaved: true)) {
            XCTAssertEqual($0 as? WendyClientError, .invalidated)
        }
        let failure = ProtectedKeychain.failure
        XCTAssertEqual(failure(.biometryNotEnrolled, false) as? WendyClientError, .unlockUnavailable)
        XCTAssertEqual(failure(.biometryNotEnrolled, true) as? WendyClientError, .invalidated)
        XCTAssertEqual(failure(.passcodeNotSet, true) as? WendyClientError, .invalidated)
        XCTAssertEqual(failure(.authenticationFailed, true) as? WendyClientError, .locked)
        XCTAssertTrue(failure(.userCancel, true) is CancellationError)
    }

    @MainActor func testInactiveAndCancelledUnlockCannotReachLogin() async throws {
        for active in [false, true] {
            let session = WendyClient()
            let store = try ProtectedKeychain(settings: settings, slot: "test", policy: .userPresence)
            let access = ForegroundUnlock(active: { active }, authorize: {
                XCTAssertTrue(active)
                throw CancellationError()
            }, invalidate: {})
            do {
                try await session.unlock(settings: settings, store: store, access: access) { _ in
                    XCTFail("Cloud login must never run when local authorization fails")
                    throw WendyClientError.failed
                }
                XCTFail("Expected unlock to fail")
            } catch is CancellationError {
                XCTAssertTrue(active)
                XCTAssertNil(session.snapshot.error)
            } catch WendyClientError.locked {
                XCTAssertFalse(active)
                XCTAssertEqual(session.snapshot.error, .locked)
            }
            XCTAssertNil(session.snapshot.activity)
            XCTAssertNil(session.snapshot.profile)
        }
    }

    @MainActor func testBackgroundRetiresAccountAndDoesNotReauthenticate() async throws {
        let session = WendyClient()
        let center = NotificationCenter()
        let store = try ProtectedKeychain(settings: settings, slot: "test", policy: .userPresence)
        let invalidated = Mutex(false)
        var calls = 0
        let access = ForegroundUnlock(center: center, active: { true }, authorize: { calls += 1 },
                                      invalidate: { invalidated.withLock { $0 = true } })
        let profile = try profile()
        var retained: Account?
        try await session.unlock(settings: settings, store: store, access: access) { account in
            retained = account
            return profile
        }
        XCTAssertEqual(session.snapshot.profile, profile)
        center.post(name: ForegroundUnlock.background, object: nil)
        XCTAssertNil(session.snapshot.profile)
        XCTAssertEqual(session.snapshot.error, .locked)
        XCTAssertTrue(invalidated.withLock { $0 })
        do {
            _ = try await XCTUnwrap(retained).restore()
            XCTFail("A retained account must not survive background entry")
        } catch WendyClientError.closed {}
        try await session.authenticate(settings: settings) { _ in profile }
        center.post(name: ForegroundUnlock.background, object: nil)
        XCTAssertEqual(session.snapshot.profile, profile)
        XCTAssertEqual(calls, 1)
        session.close()
    }

    @MainActor func testSessionReleaseRetiresProtectedDeviceAndBlockedReader() async throws {
        var session: WendyClient? = WendyClient()
        let store = try ProtectedKeychain(settings: settings, slot: "test", policy: .userPresence)
        let invalidated = Mutex(false)
        let access = ForegroundUnlock(center: NotificationCenter(), active: { true }, authorize: {},
                                      invalidate: { invalidated.withLock { $0 = true } })
        let profile = try profile()
        var retained: Account?
        try await session?.unlock(settings: settings, store: store, access: access) { account in
            retained = account
            return profile
        }
        try await session?.connect(assetID: "blocked") {
            try await Device.connect(tenant: "fixture", asset: "blocked", login: Data([1]))
        }
        let device = try XCTUnwrap(session?.snapshot.connection?.device)
        let stream = try await device.open("front")
        defer { stream.close() }
        _ = try await stream.next()
        let pending = Task { try await stream.next() }
        try await Task.sleep(for: .milliseconds(100))
        let start = ContinuousClock.now
        session = nil
        do {
            _ = try await pending.value
            XCTFail("A blocked read survived session teardown")
        } catch is WendyClientError {}
        XCTAssertLessThan(start.duration(to: .now), .seconds(2))
        XCTAssertTrue(invalidated.withLock { $0 })
        do {
            _ = try await device.cameras()
            XCTFail("A retained device survived session teardown")
        } catch WendyClientError.closed {}
        do {
            _ = try await XCTUnwrap(retained).restore()
            XCTFail("A retained account survived session teardown")
        } catch WendyClientError.closed {}
    }

    @MainActor func testBackgroundDuringUnlockRejectsLateSuccess() async throws {
        let session = WendyClient()
        let center = NotificationCenter()
        let store = try ProtectedKeychain(settings: settings, slot: "test", policy: .userPresence)
        let access = ForegroundUnlock(center: center, active: { true }, authorize: {
            center.post(name: ForegroundUnlock.background, object: nil)
        }, invalidate: {})
        do {
            try await session.unlock(settings: settings, store: store, access: access) { _ in
                XCTFail("A stale local authentication continued")
                throw WendyClientError.failed
            }
            XCTFail("Expected cancellation")
        } catch is CancellationError {}
        XCTAssertEqual(session.snapshot.error, .locked)
        XCTAssertNil(session.snapshot.activity)
        XCTAssertNil(session.snapshot.profile)
    }
}
#endif
