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
}
