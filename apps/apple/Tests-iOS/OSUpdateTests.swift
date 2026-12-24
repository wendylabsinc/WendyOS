import XCTest
import WendyHost
@_spi(Sites) @testable import WendyMobile

final class OSUpdateTests: XCTestCase {
    func testCommitMustBeNewerAndMatchInstalledVersion() throws {
        let json = #"{"status":{"hasResult":true,"outcome":"OUTCOME_COMMITTED","createdAtUnix":"12","newOsVersion":"2.0"},"install":{"active":false,"phase":"Installed","percent":100,"rebootRequired":true,"error":"","baseline":12}}"#
        var value = try JSONDecoder().decode(OSUpdateSnapshot.self, from: Data(json.utf8))
        XCTAssertFalse(value.status.verifies(value.install, installedVersion: "2.0"))
        value.status.createdAtUnix = "13"
        XCTAssertTrue(value.status.verifies(value.install, installedVersion: "2.0"))
        XCTAssertFalse(value.status.verifies(value.install, installedVersion: "1.0"))
        value.status.outcome = "OUTCOME_ROLLED_BACK"
        XCTAssertFalse(value.status.verifies(value.install, installedVersion: "2.0"))
        XCTAssertEqual(value.status.title, "Rollback awaiting verification")
        value.status.finalizedAtUnix = "14"
        XCTAssertEqual(value.status.title, "Previous OS restored")
    }
    func testRestartWaitsForANewFinalHealthResult() throws {
        let json = #"{"status":{"hasResult":true,"outcome":"OUTCOME_ROLLED_BACK","createdAtUnix":"12","finalizedAtUnix":"14"},"install":{"active":false,"phase":"Installed","percent":100,"rebootRequired":true,"error":"","baseline":12}}"#
        var value = try JSONDecoder().decode(OSUpdateSnapshot.self, from: Data(json.utf8))
        XCTAssertFalse(value.status.hasFinalResult(after: 12))
        value.status.createdAtUnix = "13"
        XCTAssertTrue(value.status.hasFinalResult(after: 12))
        value.status.finalizedAtUnix = "0"
        XCTAssertFalse(value.status.hasFinalResult(after: 12))
        value.status.finalizedAtUnix = nil
        for outcome in ["OUTCOME_ROLLBACK_FAILED", "OUTCOME_COMMIT_FAILED"] {
            value.status.outcome = outcome
            XCTAssertTrue(value.status.hasFinalResult(after: 12), outcome)
            XCTAssertFalse(value.status.hasFinalResult(after: 13), outcome)
        }
        value.status.outcome = "OUTCOME_COMMITTED"
        XCTAssertFalse(value.status.hasFinalResult(after: 12))
        value.status.finalizedAtUnix = "14"
        XCTAssertTrue(value.status.hasFinalResult(after: 12))
        value.status.outcome = "OUTCOME_UNSPECIFIED"
        XCTAssertFalse(value.status.hasFinalResult(after: 12))
    }
    func testRestartIsOfferedOnlyForAnInstalledUpdate() throws {
        let json = #"{"status":{"createdAtUnix":"12","engineStatus":{"connector":"tegrauefi","pending":{"phase":"installed"}}},"install":{"active":false,"phase":"","percent":-1,"rebootRequired":false,"error":"","baseline":0}}"#
        var value = try JSONDecoder().decode(OSUpdateSnapshot.self, from: Data(json.utf8))
        XCTAssertTrue(value.awaitsRestart)
        value.install.active = true
        XCTAssertFalse(value.awaitsRestart)
        value.install.active = false
        value.status.engineStatus?.pending?.phase = "failed"
        value.install.rebootRequired = true; value.install.baseline = 12
        XCTAssertFalse(value.awaitsRestart, "The backend refuses any other pending phase")
        value.status.engineStatus?.pending = nil
        XCTAssertTrue(value.awaitsRestart)
        value.status.createdAtUnix = "13"
        XCTAssertFalse(value.awaitsRestart, "A newer result means the restart already happened")
    }
    func testRestartNeedsAnAuthenticatedConnection() throws {
        let json = #"{"status":{"engineStatus":{"pending":{"phase":"installed"}}},"install":{"active":false,"phase":"","percent":-1,"rebootRequired":false,"error":"","baseline":0},"restartSupported":false}"#
        var value = try JSONDecoder().decode(OSUpdateSnapshot.self, from: Data(json.utf8))
        XCTAssertTrue(value.awaitsRestart)
        XCTAssertFalse(value.canRestart)
        value.restartSupported = true
        XCTAssertTrue(value.canRestart)
        value.status.engineStatus?.pending?.phase = "failed"
        XCTAssertFalse(value.canRestart)
    }
    func testUnreportedOrInvalidProgressRemainsIndeterminate() throws {
        let json = #"{"status":{},"install":{"active":true,"phase":"Starting","percent":-1,"rebootRequired":false,"error":"","baseline":0}}"#
        var value = try JSONDecoder().decode(OSUpdateSnapshot.self, from: Data(json.utf8))
        XCTAssertNil(value.install.fraction)
        value.install.percent = 20
        XCTAssertEqual(value.install.fraction, 0.2)
        value.install.percent = 101
        XCTAssertNil(value.install.fraction)
        XCTAssertFalse(value.status.verifies(value.install, installedVersion: "2.0"))
    }

    @MainActor
    func testDetachAndReattachToSameInstallation() async throws {
        let id = UUID()
        var latest = try fixture(id)
        var reads = 0
        let observer = OSUpdateObservation {
            reads += 1
            return latest
        }
        try await observer.observe { _ in observer.stopObserving() }
        XCTAssertEqual(observer.operationID, id)
        XCTAssertEqual(observer.state, .detached)
        XCTAssertEqual(observer.snapshot?.install.percent, 20)
        latest.install.active = false
        latest.install.phase = "Installed"
        latest.install.percent = 100
        try await observer.observe()
        XCTAssertEqual(reads, 2)
        XCTAssertEqual(observer.state, .inactive)
        XCTAssertEqual(observer.snapshot?.install.installed, true)
    }

    @MainActor
    func testReplacementOperationRejectedBeforeDelivery() async throws {
        let next = try fixture(UUID())
        let observer = OSUpdateObservation(operationID: UUID()) { next }
        do {
            try await observer.observe { _ in XCTFail("Unrelated progress"); observer.stopObserving() }
            XCTFail("Expected a changed operation")
        } catch OSUpdateObservation.ObservationError.operationChanged {}
        XCTAssertEqual(observer.state, .interrupted)
        XCTAssertNil(observer.snapshot)
    }

    @MainActor
    func testDetachedReadCannotReplaceNewerObservation() async throws {
        let started = AsyncCallback<Void>()
        let pending = AsyncCallback<OSUpdateSnapshot>()
        let stale = try fixture(UUID())
        let observer = OSUpdateObservation {
            started.finish(.success(()))
            return try await pending.value()
        }
        async let reading: Void = observer.observe()
        try await started.value()
        observer.stopObserving()
        var terminal = stale
        terminal.install.active = false
        terminal.install.error = "failed"
        try await observer.observe(initial: terminal)
        pending.finish(.success(stale))
        try await reading
        XCTAssertEqual(observer.state, .inactive)
        XCTAssertEqual(observer.snapshot?.install.error, "failed")
    }

    @MainActor
    func testCancellationDetachesWithoutLosingProgress() async throws {
        let next = try fixture(UUID())
        let delivered = AsyncCallback<Void>()
        let observer = OSUpdateObservation { next }
        try await withThrowingTaskGroup(of: Void.self) { group in
            group.addTask { try await Self.follow(observer, delivered: delivered) }
            try await delivered.value()
            group.cancelAll()
            do {
                try await group.waitForAll()
                XCTFail("Expected cancellation")
            } catch is CancellationError {}
        }
        XCTAssertEqual(observer.state, .detached)
        XCTAssertEqual(observer.snapshot?.install.percent, 20)
    }

    @MainActor
    private static func follow(_ observer: OSUpdateObservation, delivered: AsyncCallback<Void>) async throws {
        try await observer.observe { _ in delivered.finish(.success(())) }
    }

    private func fixture(_ id: UUID) throws -> OSUpdateSnapshot {
        let json = #"{"status":{},"install":{"id":"\#(id)","active":true,"phase":"Installing","percent":20,"rebootRequired":false,"error":"","baseline":12}}"#
        return try JSONDecoder().decode(OSUpdateSnapshot.self, from: Data(json.utf8))
    }
}
