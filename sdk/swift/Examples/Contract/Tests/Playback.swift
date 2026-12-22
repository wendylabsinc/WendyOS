import AVFoundation
import XCTest
import WendyCamera

final class Playback: XCTestCase {
    @MainActor func testViewer() async throws {
        let bytes = try Data(contentsOf: XCTUnwrap(Bundle.module.url(forResource: "test", withExtension: "h264")))
        let device = try await Device.connect(tenant: "fixture", asset: "test", login: bytes)
        defer { device.close() }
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
        for (id, expected) in [("loss", CameraError.disconnected), ("auth", .signIn)] {
            let s = try await device.open(id)
            defer { s.close() }
            if id == "loss" { _ = try await s.next() }
            do {
                _ = try await s.next()
                XCTFail("expected \(expected)")
            } catch let error as CameraError { XCTAssertEqual(error, expected) }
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
        } catch CameraError.closed {}
        var iterator = second.makeAsyncIterator()
        let chunk = try await iterator.next()
        XCTAssertEqual(chunk, bytes)
    }
}
