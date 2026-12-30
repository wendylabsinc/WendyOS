import AVFoundation
import XCTest
import WendyKit
#if DEBUG
@testable import WendyPlayback
#endif

final class Playback: XCTestCase {
    #if DEBUG
    @MainActor func testOversizedPicturesAreDiscardedUntilFirstSlice() async throws {
        let player = CameraPlayer()
        let start = Data([0, 0, 1, 0x41, 0x80])
        let continuation = Data([0, 0, 1, 0x41, 0x40])
        var batch = Data()
        for _ in 0..<256 { batch.append(continuation) }
        player.feed(start)
        for _ in 0..<64 {
            player.feed(batch)
            XCTAssertLessThanOrEqual(player.currentAU.count, 4096)
        }
        XCTAssertTrue(player.currentAU.isEmpty)
        player.feed(start)
        let large = continuation + Data(repeating: 0x55, count: 256 * 1024)
        for _ in 0..<70 {
            player.feed(large)
            XCTAssertLessThanOrEqual(player.pictureBytes, 16 * 1024 * 1024)
        }
        XCTAssertEqual(player.pictureBytes, 0)
        let layer = AVSampleBufferDisplayLayer()
        player.attach(layer: layer)
        let bytes = try Data(contentsOf: XCTUnwrap(Bundle.module.url(forResource: "test", withExtension: "h264")))
        player.feed(bytes + bytes)
        try await waitUntil { player.isDisplaying }
        XCTAssertEqual(player.imageSize?.width, 640)
        player.reset()
    }
    #endif

    @MainActor func testViewer() async throws {
        let bytes = try Data(contentsOf: XCTUnwrap(Bundle.module.url(forResource: "test", withExtension: "h264")))
        let device = try await Device.connect(tenant: "fixture", asset: "test", login: bytes)
        defer { device.close() }
        let apps = try await device.apps()
        XCTAssertEqual(apps.map(\.id), ["sample"])
        let app = try XCTUnwrap(apps.first)
        XCTAssertTrue(app.isRunning)
        try await device.stopApp(app)
        try await device.startApp(app)
        let cameras = try await device.cameras()
        XCTAssertEqual(cameras.map(\.id), ["front", "loss", "auth"])
        let stream = try await device.open("front")
        let peer = try await device.open("front")
        defer { peer.close(); stream.close() }
        let layer = AVSampleBufferDisplayLayer()
        let player = CameraPlayer()
        player.attach(layer: layer)
        for _ in 0..<40 {
            player.feed(try await stream.next())
            if layer.isReadyForDisplay { break }
        }
        XCTAssertEqual(player.imageSize?.width, 640)
        XCTAssertTrue(layer.isReadyForDisplay)
        stream.close()
        let chunk = try await peer.next()
        XCTAssertEqual(chunk, bytes)
        peer.close()
        for (id, expected) in [("loss", WendyClientError.disconnected), ("auth", .signIn)] {
            let s = try await device.open(id)
            defer { s.close() }
            if id == "loss" { _ = try await s.next() }
            do {
                _ = try await s.next()
                XCTFail("expected \(expected)")
            } catch let error as WendyClientError { XCTAssertEqual(error, expected) }
        }
        let reopened = try await device.open("front")
        defer { reopened.close() }
        let frame = try await reopened.next()
        XCTAssertEqual(frame, bytes)
    }

    @MainActor func testPlaybackCancellationAndRetry() async throws {
        let bytes = try Data(contentsOf: XCTUnwrap(Bundle.module.url(forResource: "test", withExtension: "h264")))
        let device = try await Device.connect(tenant: "fixture", asset: "test", login: bytes)
        defer { device.close() }
        let playback = CameraPlayback()
        let layer = AVSampleBufferDisplayLayer()
        playback.player.attach(layer: layer)
        let task = Task { await playback.play(device: device, cameraID: "front") }
        defer { task.cancel() }
        for _ in 0..<100 {
            if playback.state == .playing { break }
            try await Task.sleep(for: .milliseconds(40))
        }
        XCTAssertEqual(playback.state, .playing)
        XCTAssertTrue(layer.isReadyForDisplay)
        task.cancel()
        await task.value
        XCTAssertEqual(playback.state, .idle)
        XCTAssertNil(playback.player.imageSize)
        await playback.play(device: device, cameraID: "loss")
        XCTAssertEqual(playback.state, .failed(.disconnected))
        await playback.play(device: device, cameraID: "auth")
        XCTAssertEqual(playback.state, .failed(.signIn))
        playback.stop()
        XCTAssertEqual(playback.state, .idle)
    }

    @MainActor func testCancelBlockedRead() async throws {
        let bytes = try Data(contentsOf: XCTUnwrap(Bundle.module.url(forResource: "test", withExtension: "h264")))
        let device = try await Device.connect(tenant: "fixture", asset: "blocked", login: bytes)
        defer { device.close() }
        let first = try await device.open("front")
        let peer = try await device.open("front")
        defer { first.close(); peer.close() }
        _ = try await first.next()
        let pending = Task { try await first.next() }
        try await Task.sleep(for: .milliseconds(100))
        let start = ContinuousClock.now
        pending.cancel()
        do {
            _ = try await pending.value
            XCTFail("Expected cancellation")
        } catch is CancellationError {}
        XCTAssertLessThan(start.duration(to: .now), .seconds(2))
        let chunk = try await peer.next()
        XCTAssertEqual(chunk, bytes)
    }

    @MainActor func testSequenceCancellationOnlyClosesOneReader() async throws {
        let bytes = try Data(contentsOf: XCTUnwrap(Bundle.module.url(forResource: "test", withExtension: "h264")))
        let device = try await Device.connect(tenant: "fixture", asset: "test", login: bytes)
        defer { device.close() }
        let first = try await device.open("front")
        let second = try await device.open("front")
        defer { first.close(); second.close() }
        let task = Task {
            for try await _ in first {}
        }
        task.cancel()
        do {
            try await task.value
            XCTFail("Cancelled read should throw")
        } catch is CancellationError {}
        do {
            _ = try await first.next()
            XCTFail("Cancelled stream should close")
        } catch WendyClientError.closed {}
        var iterator = second.makeAsyncIterator()
        let chunk = try await iterator.next()
        XCTAssertEqual(chunk, bytes)
    }
}

extension Playback {
    @MainActor private func waitUntil(_ condition: () -> Bool) async throws {
        let deadline = ContinuousClock.now + .seconds(5)
        while !condition(), ContinuousClock.now < deadline { try await Task.sleep(for: .milliseconds(20)) }
        XCTAssertTrue(condition())
    }

    @MainActor func testPresentationStopsWithoutReadsAndRecoversOnlyWithPictures() async throws {
        let bytes = try Data(contentsOf: XCTUnwrap(Bundle.module.url(forResource: "test", withExtension: "h264")))
        let player = CameraPlayer(sink: .init(), stallTimeout: .milliseconds(600))
        let first = AVSampleBufferDisplayLayer()
        let second = AVSampleBufferDisplayLayer()
        player.attach(layer: first)
        player.attach(layer: second)
        player.beginPlayback()
        // Delimit the final fixture slice so a later delimiter cannot
        // legitimately deliver one last pending picture during the stall.
        player.feed(bytes + Data([0, 0, 1, 9, 16, 0, 0, 1, 9, 16]))
        try await waitUntil { player.isDisplaying }
        player.detach(layer: first)
        // Nothing else arrives. A sticky ready flag must not mask this stall.
        try await waitUntil { player.presentationState == .stalled }
        let last = try XCTUnwrap(player.lastPresentedAt)
        for _ in 0..<15 {
            player.feed(Data([0, 0, 1, 9, 16]))
            try await Task.sleep(for: .milliseconds(40))
        }
        XCTAssertEqual(player.lastPresentedAt, last)
        XCTAssertFalse(player.isDisplaying)
        player.feed(bytes)
        try await waitUntil { player.isDisplaying }
        player.detach(layer: second)
        XCTAssertFalse(player.isDisplaying)
        XCTAssertNil(player.lastPresentedAt)
        player.attach(layer: second)
        player.feed(bytes)
        player.reset()
        try await Task.sleep(for: .milliseconds(750))
        XCTAssertEqual(player.presentationState, .idle)
        XCTAssertNil(player.lastPresentedAt)
    }

    @MainActor func testDefaultPolicyLeavesStalledSubscriptionOpen() async throws {
        let device = try await Device.connect(tenant: "fixture", asset: "test", login: Data([0, 0, 1, 9, 16]))
        defer { device.close() }
        let playback = CameraPlayback(stallTimeout: .milliseconds(400))
        let layer = AVSampleBufferDisplayLayer()
        playback.player.attach(layer: layer)
        let task = Task { await playback.play(device: device, cameraID: "front") }
        defer { task.cancel() }
        try await waitUntil { playback.state == .stalled }
        try await Task.sleep(for: .seconds(1))
        XCTAssertEqual(playback.state, .stalled)
        playback.stop()
        await task.value
        XCTAssertEqual(playback.state, .idle)
    }

    @MainActor func testBytesWithoutPicturesRetryOnceThenStop() async throws {
        let device = try await Device.connect(tenant: "fixture", asset: "test", login: Data([0, 0, 1, 9, 16]))
        defer { device.close() }
        let playback = CameraPlayback(stallTimeout: .milliseconds(600), restartOnStall: true)
        let layer = AVSampleBufferDisplayLayer()
        playback.player.attach(layer: layer)
        _ = CameraView(device: device, cameraID: "front", playback: playback)
        let task = Task { await playback.play(device: device, cameraID: "front") }
        defer { task.cancel() }
        try await waitUntil { playback.state == .stalled }
        try await waitUntil { playback.state == .recovering }
        try await waitUntil { playback.state == .failed(.stalled) }
        XCTAssertNil(playback.player.lastPresentedAt)
        playback.stop()
        await task.value
        XCTAssertEqual(playback.state, .idle)
    }

    @MainActor func testStopDuringRecoveryPreventsLateReopen() async throws {
        let device = try await Device.connect(tenant: "fixture", asset: "test", login: Data([0, 0, 1, 9, 16]))
        defer { device.close() }
        let playback = CameraPlayback(stallTimeout: .milliseconds(400), restartOnStall: true)
        let layer = AVSampleBufferDisplayLayer()
        playback.player.attach(layer: layer)
        let task = Task { await playback.play(device: device, cameraID: "front") }
        defer { task.cancel() }
        try await waitUntil { playback.state == .stalled }
        playback.stop()
        await task.value
        XCTAssertEqual(playback.state, .idle)
        XCTAssertNil(playback.player.lastPresentedAt)
    }
}
