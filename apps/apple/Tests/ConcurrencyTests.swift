import AVFoundation
import WendyHost
import XCTest
import os
#if os(iOS)
@_spi(Sites) @testable import WendyMobile
#else
@_spi(Sites) @testable import WendyDesktop
#endif

@MainActor
final class ConcurrencyTests: XCTestCase {
    func testCompressedBytesAloneCannotKeepTheCameraLive() throws {
        let feed = CameraFeed(camera: Camera(id: 1, name: "Test"))
        let layer = AVSampleBufferDisplayLayer()
        feed.decoder.attach(layer: layer)
        feed.start(stream: 42)
        let deadline = try XCTUnwrap(feed.nextAutoStartDate)
        for _ in 0..<10 {
            feed.receive(BridgeEvent(session: 1, stream: 42, payload: .video(Data([0, 0, 1, 9, 16]))))
        }
        XCTAssertFalse(feed.receivedVideo)
        XCTAssertNil(feed.lastVideoReceivedAt)
        XCTAssertTrue(feed.shouldAutoStart(at: deadline))

        feed.decoder.detach(layer: layer)
        XCTAssertFalse(feed.decoder.hasAttachedDisplay)
        XCTAssertFalse(feed.shouldAutoStart(at: deadline))
        XCTAssertFalse(feed.receivedVideo)
        feed.decoder.attach(layer: layer)
        XCTAssertTrue(feed.shouldAutoStart(at: deadline))
        feed.pause(manually: true)
        XCTAssertNil(feed.nextAutoStartDate)
    }

    func testPreviewSessionsOwnSeparateGoHandlesAndRetireOnClose() async throws {
        let first = try XCTUnwrap(PreviewSession())
        let second = try XCTUnwrap(PreviewSession())
        XCTAssertNotEqual(first.id, second.id)
        first.cancel()
        await first.close()
        await first.close()

        do {
            try await first.play("retired")
            XCTFail("Retired preview accepted a new subscription")
        } catch let failure as WendyError {
            XCTAssertTrue(failure.message.contains("closed"))
        }
        var retired = first.events.makeAsyncIterator()
        let end = try await retired.next()
        XCTAssertNil(end)

        let started = AsyncCallback<Void>()
        try await withThrowingTaskGroup(of: Bool.self) { group in
            group.addTask {
                var reader = second.events.makeAsyncIterator()
                started.finish(.success(()))
                return try await reader.next() == nil
            }
            try await started.value()
            var duplicate = second.events.makeAsyncIterator()
            do {
                _ = try await duplicate.next()
                XCTFail("The second preview must still have its original reader.")
            } catch let error as WendyError { XCTAssertEqual(error.code, .serviceBusy) }
            await second.close()
            let finished = try await group.next()
            XCTAssertEqual(finished, true)
        }
    }

    func testCancellingPreviewReadUnblocksNativeWait() async throws {
        let session = try XCTUnwrap(PreviewSession())
        let started = AsyncCallback<Void>()
        try await withThrowingTaskGroup(of: Bool.self) { group in
            group.addTask {
                var reader = session.events.makeAsyncIterator()
                started.finish(.success(()))
                do { _ = try await reader.next(); return false }
                catch is CancellationError { return true }
            }
            try await started.value()
            group.cancelAll()
            let cancelled = try await group.next()
            XCTAssertEqual(cancelled, true)
        }
        await session.close()
    }


    func testPairingTabChangeStartsNewScanBeforePreviousScanFinishes() async {
        let scan = PairingScan()
        let liteStarted = AsyncCallback<Void>()
        let liteResult = AsyncCallback<PairingSnapshot>()
        let cameraStarted = AsyncCallback<Void>()
        let cameraResult = AsyncCallback<PairingSnapshot>()
        await withTaskGroup(of: Void.self) { group in
            group.addTask {
                await scan.refresh(session: 1) { _, kind in
                    XCTAssertEqual(kind, .lite)
                    liteStarted.finish(.success(()))
                    return try await liteResult.value()
                }
            }
            _ = try? await liteStarted.value()
            XCTAssertTrue(scan.loading)
            scan.kind = .camera
            XCTAssertFalse(scan.loading)
            group.addTask {
                await scan.refresh(session: 1) { _, kind in
                    XCTAssertEqual(kind, .camera)
                    cameraStarted.finish(.success(()))
                    return try await cameraResult.value()
                }
            }
            _ = try? await cameraStarted.value()
            // A cancelled native scan may still finish after the next tab starts.
            liteResult.finish(.success(PairingSnapshot(devices: [Self.pairingDevice("old sensor")], warning: "old warning")))
            await group.next()
            XCTAssertTrue(scan.loading)
            XCTAssertTrue(scan.devices.isEmpty)
            XCTAssertEqual(scan.warning, "")
            cameraResult.finish(.success(PairingSnapshot(devices: [Self.pairingDevice("camera")], warning: "camera warning")))
            await group.next()
        }
        XCTAssertFalse(scan.loading)
        XCTAssertEqual(scan.devices.map(\.id), ["camera"])
        XCTAssertEqual(scan.warning, "camera warning")
    }

    func testPairingLateFailureDoesNotReplaceNewTabResults() async {
        let scan = PairingScan()
        let started = AsyncCallback<Void>()
        let staleResult = AsyncCallback<PairingSnapshot>()
        await withTaskGroup(of: Void.self) { group in
            group.addTask {
                await scan.refresh(session: 1) { _, _ in
                    started.finish(.success(()))
                    return try await staleResult.value()
                }
            }
            _ = try? await started.value()
            scan.kind = .camera
            await scan.refresh(session: 1) { _, _ in
                PairingSnapshot(devices: [Self.pairingDevice("camera")], warning: "")
            }
            staleResult.finish(.failure(WendyError(message: "Old scan timed out")))
            await group.next()
        }
        XCTAssertNil(scan.error)
        XCTAssertFalse(scan.loading)
        XCTAssertEqual(scan.devices.map(\.id), ["camera"])
    }

    private static func pairingDevice(_ id: String) -> PairingDevice {
        PairingDevice(id: id, name: id, address: "", detail: "", cameraID: 0,
                      paired: false, connected: false, canPair: true)
    }

    func testSettingsDetailLoadsAfterCancelledMenuReadDrains() async {
        let probe = SettingsNavigationProbe()
        await withTaskGroup(of: Void.self) { group in
            group.addTask {
                await withTaskGroup(of: Void.self) { menu in
                    menu.addTask { await probe.loadMenu() }
                    _ = try? await probe.started.value()
                    menu.cancelAll()
                    probe.cancelled.finish(.success(()))
                }
            }
            _ = try? await probe.cancelled.value()
            group.addTask { await probe.loadDetail() }
            _ = try? await probe.detailStarted.value()
            probe.release.signal()
        }
        XCTAssertFalse(probe.menuPublished)
        XCTAssertTrue(probe.detailPublished)
    }

    func testCancelledQueuedWorkDoesNotCallTheBridge() async {
        let queue = DispatchQueue(label: "test.cancelled-bridge")
        queue.suspend()
        let called = OSAllocatedUnfairLock(initialState: false)
        let started = AsyncCallback<Void>()
        await withTaskGroup(of: Bool.self) { group in
            group.addTask {
                started.finish(.success(()))
                do {
                    _ = try await BlockingWork.run(on: queue) { called.withLock { $0 = true }; return 42 }
                    return false
                } catch { return error is CancellationError }
            }
            _ = try? await started.value()
            group.cancelAll()
            queue.resume()
            let cancelled = await group.next()
            XCTAssertEqual(cancelled, true)
        }
        XCTAssertFalse(called.withLock { $0 })
    }

    func testRunningBridgeFinishesBeforeCancellationReturns() async {
        let queue = DispatchQueue(label: "test.running-bridge")
        let release = DispatchSemaphore(value: 0)
        let started = AsyncCallback<Void>()
        let finished = OSAllocatedUnfairLock(initialState: false)
        await withTaskGroup(of: Bool.self) { group in
            group.addTask {
                do {
                    _ = try await BlockingWork.run(on: queue) {
                        started.finish(.success(()))
                        release.wait()
                        finished.withLock { $0 = true }
                        return 42
                    }
                    return false
                } catch { return error is CancellationError }
            }
            _ = try? await started.value()
            group.cancelAll()
            XCTAssertFalse(finished.withLock { $0 })
            release.signal()
            let cancelled = await group.next()
            XCTAssertEqual(cancelled, true)
        }
        XCTAssertTrue(finished.withLock { $0 })
    }

    func testCleanupRunsInCancelledTask() async throws {
        try await withThrowingTaskGroup(of: Int.self) { group in
            group.addTask {
                withUnsafeCurrentTask { $0?.cancel() }
                return try await BlockingWork.run(on: .global(), unlessCancelled: false) { 42 }
            }
            let result = try await group.next()
            XCTAssertEqual(result, 42)
        }
    }

    func testCallbackHandlesCompletionBeforeWaitAndDuplicateCompletion() async throws {
        let callback = AsyncCallback<Int>()
        callback.finish(.success(42))
        callback.finish(.success(100))
        let result = try await callback.value()
        XCTAssertEqual(result, 42)
    }

    func testCallbackHandlesCancellationBeforeWait() async {
        let callback = AsyncCallback<Int>()
        await withTaskGroup(of: Bool.self) { group in
            group.addTask {
                withUnsafeCurrentTask { $0?.cancel() }
                do { _ = try await callback.value(); return false }
                catch { return error is CancellationError }
            }
            let cancelled = await group.next()
            XCTAssertEqual(cancelled, true)
        }
        callback.finish(.success(42))
    }

    func testCallbackCancellationUnblocksWaitingTask() async {
        let callback = AsyncCallback<Int>()
        let started = AsyncCallback<Void>()
        await withTaskGroup(of: Bool.self) { group in
            group.addTask {
                started.finish(.success(()))
                do { _ = try await callback.value(); return false }
                catch { return error is CancellationError }
            }
            _ = try? await started.value()
            group.cancelAll()
            let cancelled = await group.next()
            XCTAssertEqual(cancelled, true)
        }
        callback.finish(.success(42))
    }

    func testActionScopeCancelsAndJoinsChildren() async {
        let actions = AsyncActions()
        let started = AsyncCallback<Void>()
        var cleanedUp = false
        actions.submit {
            defer { cleanedUp = true }
            started.finish(.success(()))
            try? await Task.sleep(for: .seconds(60))
        }
        await withTaskGroup(of: Void.self) { group in
            group.addTask { await actions.run() }
            _ = try? await started.value()
            group.cancelAll()
        }
        XCTAssertTrue(cleanedUp)
    }

    func testActionScopeDrainsAndCanRestart() async {
        let actions = AsyncActions()
        var completed = 0
        for _ in 0..<2 {
            let started = AsyncCallback<Void>()
            actions.submit {
                completed += 1
                started.finish(.success(()))
            }
            await withTaskGroup(of: Void.self) { group in
                group.addTask { await actions.run() }
                _ = try? await started.value()
                await actions.finishAndWait()
            }
        }
        XCTAssertEqual(completed, 2)
    }

    func testCleanupDrainsWithoutAnActiveView() async {
        let actions = AsyncActions()
        var completed = false
        actions.submit { completed = true }
        await actions.finishAndWait()
        XCTAssertTrue(completed)
    }
}

@MainActor
private final class SettingsNavigationProbe {
    private let read = DeviceSettingsRead()
    nonisolated let started = AsyncCallback<Void>()
    nonisolated let cancelled = AsyncCallback<Void>()
    nonisolated let detailStarted = AsyncCallback<Void>()
    nonisolated let release = DispatchSemaphore(value: 0)
    private let queue = DispatchQueue(label: "test.settings-navigation")
    private var activeReads = 0
    private(set) var menuPublished = false
    private(set) var detailPublished = false

    func loadMenu() async {
        await read.run { [self] in
            activeReads += 1
            defer { activeReads -= 1 }
            do {
                _ = try await BlockingWork.run(on: queue) { [started, release] in
                    started.finish(.success(()))
                    release.wait()
                }
                menuPublished = true
            } catch {}
        }
    }
    func loadDetail() async {
        detailStarted.finish(.success(()))
        await read.run { [self] in
            XCTAssertEqual(activeReads, 0)
            detailPublished = true
        }
    }
}

@MainActor
extension ConcurrencyTests {
    func testWiFiLostJoinReplyVerifiesSSIDWithoutRepeatingMutation() async throws {
        let transport = WiFiTransportFixture(snapshots: [
            DeviceWiFiSnapshot(connected: true, ssid: "Old"),
            DeviceWiFiSnapshot(connected: true, ssid: "New")
        ], loseJoinReply: true)
        let settings = DeviceWiFiSettings(client: transport)
        await settings.open(selector: "mesh:test", secure: false)
        try await settings.join(ssid: "New", password: "password", security: 4, hidden: false)
        XCTAssertEqual(settings.notice, "Connected to New.")
        XCTAssertNil(settings.error)
        let counts = await transport.counts()
        XCTAssertEqual(counts.joins, 1)
        XCTAssertEqual(counts.scans, [true, false])
        await settings.close()
    }

    func testWiFiUnconfirmedJoinRetainsRequestedSSIDForReadOnlyRetry() async {
        let transport = WiFiTransportFixture(snapshots: [
            DeviceWiFiSnapshot(connected: true, ssid: "Old"),
            DeviceWiFiSnapshot(connected: true, ssid: "Old"),
            DeviceWiFiSnapshot(connected: true, ssid: "New")
        ], loseJoinReply: true)
        let settings = DeviceWiFiSettings(client: transport)
        await settings.open(selector: "mesh:test", secure: false)
        do {
            try await settings.join(ssid: "New", password: "password", security: 4, hidden: false)
            XCTFail("Unchanged SSID must not report success")
        } catch { }
        XCTAssertEqual(settings.requestedSSID, "New")
        XCTAssertTrue(settings.notice?.contains("Still connected to Old") == true)
        await settings.refresh(scan: false)
        XCTAssertEqual(settings.notice, "Connected to New.")
        let counts = await transport.counts()
        XCTAssertEqual(counts.joins, 1)
        await settings.close()
    }

    func testWiFiSavedNetworkCheckmarkUsesLatestStatus() async throws {
        let old = DeviceWiFiNetwork(ssid: "Old", security: 4, signal: nil, known: true, connected: true, priority: 0)
        let new = DeviceWiFiNetwork(ssid: "New", security: 4, signal: nil, known: true, connected: false, priority: 0)
        let transport = WiFiTransportFixture(snapshots: [
            DeviceWiFiSnapshot(connected: true, ssid: "Old", known: [old, new]),
            DeviceWiFiSnapshot(connected: true, ssid: "New")
        ])
        let settings = DeviceWiFiSettings(client: transport)
        await settings.open(selector: "mesh:test", secure: false)
        try await settings.join(ssid: "New", password: "", security: 4, hidden: false)
        XCTAssertEqual(settings.networks.filter(\.connected).map(\.ssid), ["New"])
        await settings.close()
    }

    func testWiFiJoinWaitsForAVerifiedStatus() async throws {
        let transport = WiFiTransportFixture(snapshots: [
            DeviceWiFiSnapshot(connected: true, ssid: "Old"),
            DeviceWiFiSnapshot(connected: true, ssid: "Old"),
            DeviceWiFiSnapshot(connected: true, ssid: "New")
        ], failReadAt: 2)
        let settings = DeviceWiFiSettings(client: transport)
        await settings.open(selector: "mesh:test", secure: false)
        await settings.refresh(scan: true)
        XCTAssertFalse(settings.statusVerified)
        do {
            try await settings.join(ssid: "New", password: "password", security: 4, hidden: false)
            XCTFail("A change must wait for a status read that succeeded")
        } catch { }
        var counts = await transport.counts()
        XCTAssertEqual(counts.joins, 0)
        XCTAssertNil(settings.requestedSSID)
        XCTAssertNil(settings.notice)
        await settings.refresh(scan: true)
        XCTAssertTrue(settings.statusVerified)
        try await settings.join(ssid: "New", password: "password", security: 4, hidden: false)
        counts = await transport.counts()
        XCTAssertEqual(counts.joins, 1)
        XCTAssertEqual(settings.notice, "Connected to New.")
        await settings.close()
    }

    func testWiFiRejectedJoinIsNotConfirmedByAStatusThatAlreadyMatched() async {
        let rejection = "The network did not accept the password."
        let transport = WiFiTransportFixture(snapshots: [
            DeviceWiFiSnapshot(connected: true, ssid: "Home"),
            DeviceWiFiSnapshot(connected: true, ssid: "Home")
        ], joinFailure: DeviceWiFiJoinFailure(stage: .rejected, underlying: WendyError(message: rejection)))
        let settings = DeviceWiFiSettings(client: transport)
        await settings.open(selector: "mesh:test", secure: false)
        do {
            try await settings.join(ssid: "Home", password: "mistyped", security: 4, hidden: false)
            XCTFail("A join the device rejected must not report success")
        } catch { XCTAssertEqual(error.localizedDescription, rejection) }
        XCTAssertEqual(settings.error, rejection)
        XCTAssertNil(settings.notice)
        XCTAssertTrue(settings.statusVerified)
        let counts = await transport.counts()
        XCTAssertEqual(counts.scans, [true, false])
        await settings.close()
    }

    func testWiFiUnsentJoinLeavesStatusAndRequestAsTheyWere() async {
        let transport = WiFiTransportFixture(snapshots: [
            DeviceWiFiSnapshot(connected: true, ssid: "Old")
        ], joinFailure: DeviceWiFiJoinFailure(stage: .notSent, underlying: WendyError(message: "Enter the password.")))
        let settings = DeviceWiFiSettings(client: transport)
        await settings.open(selector: "mesh:test", secure: false)
        do {
            try await settings.join(ssid: "New", password: "", security: 4, hidden: false)
            XCTFail("A join that was not sent must not report success")
        } catch { }
        XCTAssertEqual(settings.error, "Enter the password.")
        XCTAssertNil(settings.requestedSSID)
        XCTAssertTrue(settings.statusVerified)
        let counts = await transport.counts()
        XCTAssertEqual(counts.scans, [true])
        await settings.close()
    }

    func testWiFiRefreshOnlyChecksStatusWhileAChangeIsInDoubt() async {
        let transport = WiFiTransportFixture(snapshots: [
            DeviceWiFiSnapshot(connected: true, ssid: "Old"),
            DeviceWiFiSnapshot(),
            DeviceWiFiSnapshot(connected: true, ssid: "New")
        ], loseJoinReply: true)
        let settings = DeviceWiFiSettings(client: transport)
        await settings.open(selector: "mesh:test", secure: false)
        XCTAssertFalse(settings.awaitingConfirmation)
        _ = try? await settings.join(ssid: "New", password: "password", security: 4, hidden: false)
        XCTAssertTrue(settings.awaitingConfirmation)
        await settings.refresh(scan: false)
        XCTAssertEqual(settings.notice, "Connected to New.")
        XCTAssertFalse(settings.awaitingConfirmation)
        await settings.close()
    }

    func testWiFiRefreshRescansAfterAJoinTheDeviceDidNotMake() async {
        // The reply was lost and the device still reports its old network.
        var transport = WiFiTransportFixture(snapshots: [
            DeviceWiFiSnapshot(connected: true, ssid: "Old"),
            DeviceWiFiSnapshot(connected: true, ssid: "Old")
        ], loseJoinReply: true)
        var settings = DeviceWiFiSettings(client: transport)
        await settings.open(selector: "mesh:test", secure: false)
        _ = try? await settings.join(ssid: "New", password: "password", security: 4, hidden: false)
        XCTAssertTrue(settings.notice?.contains("Still connected to Old") == true)
        XCTAssertFalse(settings.awaitingConfirmation)
        await settings.close()
        // A device without Wi-Fi answered that it did not join.
        transport = WiFiTransportFixture(snapshots: [DeviceWiFiSnapshot(), DeviceWiFiSnapshot()],
            joinFailure: DeviceWiFiJoinFailure(stage: .rejected, underlying: WendyError(message: "Rejected.")))
        settings = DeviceWiFiSettings(client: transport)
        await settings.open(selector: "mesh:test", secure: false)
        _ = try? await settings.join(ssid: "New", password: "mistyped", security: 4, hidden: false)
        XCTAssertEqual(settings.error, "Rejected.")
        XCTAssertFalse(settings.awaitingConfirmation)
        await settings.close()
    }

    func testWiFiUnverifiedStatusMarksNoNetworkConnected() async {
        let old = DeviceWiFiNetwork(ssid: "Old", security: 4, signal: nil, known: true, connected: true, priority: 0)
        let transport = WiFiTransportFixture(snapshots: [
            DeviceWiFiSnapshot(connected: true, ssid: "Old", networks: [old], known: [old])
        ], loseJoinReply: true, failReadAt: 2)
        let settings = DeviceWiFiSettings(client: transport)
        await settings.open(selector: "mesh:test", secure: false)
        XCTAssertEqual(settings.networks.filter(\.connected).map(\.ssid), ["Old"])
        do {
            try await settings.join(ssid: "New", password: "password", security: 4, hidden: false)
            XCTFail("A join that could not be read back must not report success")
        } catch { }
        XCTAssertEqual(settings.networks.map(\.ssid), ["Old"])
        XCTAssertTrue(settings.networks.filter(\.connected).isEmpty)
        await settings.close()
    }

    func testWiFiFailedRefreshDoesNotKeepReportingVerifiedConnection() async throws {
        let transport = WiFiTransportFixture(snapshots: [
            DeviceWiFiSnapshot(connected: true, ssid: "Old"),
            DeviceWiFiSnapshot(connected: true, ssid: "New")
        ], failReadAt: 3)
        let settings = DeviceWiFiSettings(client: transport)
        await settings.open(selector: "mesh:test", secure: false)
        try await settings.join(ssid: "New", password: "password", security: 4, hidden: false)
        XCTAssertEqual(settings.notice, "Connected to New.")
        await settings.refresh(scan: false)
        XCTAssertNotEqual(settings.notice, "Connected to New.")
        XCTAssertNotNil(settings.error)
        await settings.close()
    }

    func testWiFiClosedSheetRejectsLateReadAndFurtherMutations() async {
        let started = AsyncCallback<Void>()
        let response = AsyncCallback<DeviceWiFiSnapshot>()
        let transport = WiFiTransportFixture(snapshots: [], readStarted: started, delayedRead: response)
        let settings = DeviceWiFiSettings(client: transport)
        await withTaskGroup(of: Void.self) { group in
            group.addTask { await settings.open(selector: "mesh:test", secure: false) }
            _ = try? await started.value()
            settings.cancel()
            await settings.close()
            response.finish(.success(DeviceWiFiSnapshot(connected: true, ssid: "Late")))
            await group.waitForAll()
        }
        XCTAssertFalse(settings.isOpen)
        XCTAssertNil(settings.snapshot)
        do {
            try await settings.join(ssid: "Other", password: "password", security: 4, hidden: false)
            XCTFail("Closed settings must not mutate the device")
        } catch { }
        let counts = await transport.counts()
        XCTAssertEqual(counts.joins, 0)
        XCTAssertEqual(counts.closes, 1)
    }
}

private actor WiFiTransportFixture: DeviceWiFiTransport {
    var snapshots: [DeviceWiFiSnapshot]
    let loseJoinReply: Bool
    let joinFailure: DeviceWiFiJoinFailure?
    let failReadAt: Int?
    let readStarted: AsyncCallback<Void>?
    let delayedRead: AsyncCallback<DeviceWiFiSnapshot>?
    var scans: [Bool] = []
    var joins = 0
    var closes = 0
    init(snapshots: [DeviceWiFiSnapshot], loseJoinReply: Bool = false, joinFailure: DeviceWiFiJoinFailure? = nil,
         failReadAt: Int? = nil, readStarted: AsyncCallback<Void>? = nil, delayedRead: AsyncCallback<DeviceWiFiSnapshot>? = nil) {
        self.snapshots = snapshots; self.loseJoinReply = loseJoinReply; self.joinFailure = joinFailure; self.failReadAt = failReadAt
        self.readStarted = readStarted; self.delayedRead = delayedRead
    }
    nonisolated func create(selector: String, secure: Bool) -> UInt64 { 1 }
    func read(_ handle: UInt64, scan: Bool) async throws -> DeviceWiFiSnapshot {
        scans.append(scan)
        if scans.count == failReadAt { throw WendyError(message: "Device unreachable") }
        if let delayedRead {
            readStarted?.finish(.success(()))
            return try await delayedRead.value()
        }
        return snapshots.removeFirst()
    }
    func join(_ handle: UInt64, ssid: String, password: String, security: Int32, hidden: Bool) async throws {
        joins += 1
        if loseJoinReply { throw WendyError(message: "The connection dropped before the reply arrived.") }
        if let joinFailure { throw joinFailure }
    }
    nonisolated func cancel(_ handle: UInt64) { }
    func close(_ handle: UInt64) async { closes += 1 }
    func counts() -> (joins: Int, scans: [Bool], closes: Int) { (joins, scans, closes) }
}
