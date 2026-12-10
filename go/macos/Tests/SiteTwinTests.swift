import Foundation
import Testing
import simd
import AVFoundation
@preconcurrency import SceneKit

#if os(iOS)
@testable import WendyMobile
#else
@testable import WendyDesktop
#endif

@Test func siteNavigationCancellationDoesNotBecomeAnAlert() {
    #expect(isCancelledSiteOperation(CancellationError()))
    #expect(isCancelledSiteOperation(URLError(.cancelled)))
    // URLSession can deliver cancellation through the NSError bridge.
    #expect(isCancelledSiteOperation(NSError(domain: NSURLErrorDomain, code: NSURLErrorCancelled)))
    #expect(isCancelledSiteOperation(WendyError(message: "cancelled", code: .cancelled)))
    #expect(!isCancelledSiteOperation(URLError(.timedOut)))
    #expect(!isCancelledSiteOperation(WendyError(message: "Device unavailable", code: .networkUnavailable)))
}

@MainActor @Test func robotConnectionUsesTheReportedRecovery() {
    let denied = WendyError(message: "Connection unavailable", code: .accessDenied)
    #expect(!SiteRobotMapModel.shouldRetryConnection(denied, wasConnected: true))
    let busy = WendyError(message: "Another controller holds the lease", code: .serviceBusy, remedy: .wait)
    #expect(SiteRobotMapModel.shouldRetryConnection(busy))
}

@Suite @MainActor struct CameraWallPlacementTests {
    private func room() -> SCNScene {
        let scene = SCNScene()
        let wall = SCNNode(geometry: SCNBox(width: 2, height: 2, length: 0.16, chamferRadius: 0))
        wall.name = "Wall0"
        wall.position.z = -0.08
        scene.rootNode.addChildNode(wall)
        SCNTransaction.flush()
        return scene
    }

    @Test func clearsWallWithoutChangingHeightOrLateralOffset() {
        let scene = room()
        for z: Float in [-0.18, -0.08, 0.04] {
            let result = SiteCameraWallPlacement.displayPosition(SIMD3(0.2, 0.3, z), forward: SIMD3(0, 0, 1), in: scene.rootNode)
            #expect(simd_distance(result, SIMD3(0.2, 0.3, 0.09)) < 0.0001)
        }
    }

    @Test func leavesClearDistantAndNonWallPositionsAlone() {
        let scene = room()
        for position: SIMD3<Float> in [SIMD3(0, 0, 0.5), SIMD3(0, 0, -0.8), SIMD3(0, 2, -0.1), SIMD3(2, 0, -0.1)] {
            #expect(SiteCameraWallPlacement.displayPosition(position, forward: SIMD3(0, 0, 1), in: scene.rootNode) == position)
        }
        let position = SIMD3<Float>(0, 0, -0.1)
        #expect(SiteCameraWallPlacement.displayPosition(position, forward: SIMD3(0, 0, -1), in: scene.rootNode) == position)
        scene.rootNode.childNodes[0].name = "Storage0"
        #expect(SiteCameraWallPlacement.displayPosition(position, forward: SIMD3(0, 0, 1), in: scene.rootNode) == position)
    }

    @Test func respectsModelRotationAndMetricScale() {
        let scene = room()
        let model = SCNNode()
        scene.rootNode.childNodes.forEach { model.addChildNode($0) }
        scene.rootNode.addChildNode(model)
        model.scale = SCNVector3(2, 2, 2)
        model.eulerAngles.y = .pi / 3
        model.position = SCNVector3(3, 0, -2)
        SCNTransaction.flush()
        let origin = SIMD3<Float>(model.convertPosition(SCNVector3(0.2, 0.3, -0.1), to: nil))
        let normal = simd_normalize(SIMD3<Float>(model.convertVector(SCNVector3(0, 0, 1), to: nil)))
        let expected = SIMD3<Float>(model.convertPosition(SCNVector3(0.2, 0.3, 0), to: nil)) + normal * 0.09
        #expect(simd_distance(SiteCameraWallPlacement.displayPosition(origin, forward: normal, in: model), expected) < 0.0001)
    }
}

@Test func cameraFOVUsesCalibrationAndOffCenterPrincipalPoint() throws {
    var lens = SiteCameraLens(width: 640, height: 480, fx: 320, fy: 320, cx: 320, cy: 240,
        distortionModel: "none", distortion: [], measured: true, note: "fixture", captureMode: "full")
    #expect(abs(try #require(lens.horizontalFOV) - 90) < 0.0001)
    #expect(abs(try #require(lens.verticalFOV) - 73.739795) < 0.0001)
    lens.cx = 200
    let expected = (atan(200.0/320) + atan(440.0/320)) * 180 / Double.pi
    #expect(abs(try #require(lens.horizontalFOV) - expected) < 0.0001)
    lens.fx = .nan
    #expect(lens.horizontalFOV == nil)
    #expect(lens.boundaryRays == nil)
}

@Test func cameraBrownDistortionIsInvertedAndChecked() throws {
    var lens = SiteCameraLens(width: 640, height: 480, fx: 500, fy: 500, cx: 320, cy: 240,
        distortionModel: "brown_conrady", distortion: [0.08, -0.01, 0, 0, 0], measured: true, note: "fixture", captureMode: "full")
    let u = 0.4, v = 0.2
    let r2 = u*u+v*v, radial = 1+0.08*0.2-0.01*0.04
    #expect(abs(r2-0.2)<0.000001)
    let ray = try #require(lens.ray(x: 320+500*u*radial, y: 240+500*v*radial))
    #expect(abs(ray.x/ray.z-u)<0.000001)
    #expect(abs(ray.y/ray.z-v)<0.000001)
    #expect(lens.boundaryRays?.count == 32)
    lens.distortion = [-100,0,0,0,0]
    #expect(lens.boundaryRays == nil)
}

@Test func cameraPoseRejectsStaleAmbiguousAndWrongModelTransforms() throws {
    let site = Site(name: "Room"), now = Date()
    var pose = SiteCameraPose(modelRevision: site.modelRevision, position: SitePoint(x: 1,y: 2,z: 3),
        rotation: SIMD4(0,1,0,0), method: 1, provenance: "test", observedAt: now, validUntil: now.addingTimeInterval(60))
    var metadata = SiteCameraMetadata(sourceID: "camera", revision: 1, lens: nil, poses: [pose])
    #expect(metadata.pose(in: site, now: now) != nil)
    #expect(abs(pose.yaw)<0.00001 && abs(pose.pitch)<0.00001)
    #expect(metadata.pose(in: site, now: now.addingTimeInterval(61)) == nil)
    var replaced = site; replaced.replaceModel()
    #expect(metadata.pose(in: replaced, now: now) == nil)
    metadata.poses.append(pose)
    #expect(metadata.pose(in: site, now: now) == nil)
    pose.rotation = SIMD4(0,2,0,0)
    #expect(!pose.isCurrent(revision: site.modelRevision, now: now))
}

@Test func movingToAnotherScanInvalidatesEveryPlacement() {
    var site = Site(
        name: "Office",
        cameras: [
            SiteCamera(
                gatewayID: "org/device",
                sourceID: "camera-1",
                name: "Door",
                position: .init(x: 1, y: 2, z: 3)
            )
        ]
    )
    let originalRevision = site.modelRevision
    site.replaceModel()
    #expect(site.modelRevision != originalRevision)
    #expect(site.cameras.first?.position == nil)
}

@Test func staleFutureAndWrongModelObservationsAreNotCurrent() {
    let camera = SiteCamera(gatewayID: "org/device", sourceID: "thermal-1", name: "Thermal")
    var site = Site(name: "Office", cameras: [camera])
    let now = Date(timeIntervalSince1970: 1000)
    var reading = SiteObservation(
        sensorID: camera.id,
        modelRevision: site.modelRevision,
        capturedAt: now.addingTimeInterval(-1),
        receivedAt: now,
        value: 24.5,
        unit: "°C"
    )
    #expect(reading.isCurrent(in: site, now: now))
    #expect(!reading.isCurrent(in: site, now: now.addingTimeInterval(6)))
    reading.capturedAt = now.addingTimeInterval(10)
    #expect(!reading.isCurrent(in: site, now: now))
    reading.capturedAt = now
    reading.value = .nan
    #expect(!reading.isCurrent(in: site, now: now))
    reading.value = 24.5
    site.replaceModel()
    #expect(!reading.isCurrent(in: site, now: now))
}

@Test func duplicateSourcesAndInvalidCoordinatesAreRejected() throws {
    let camera = SiteCamera(gatewayID: "org/device", sourceID: "camera-1", name: "Door")
    var site = Site(name: "Office", cameras: [camera])
    try site.validate()
    site.cameras.append(
        SiteCamera(gatewayID: camera.gatewayID, sourceID: camera.sourceID, name: "Duplicate")
    )
    #expect(throws: SiteError.self) { try site.validate() }
    site.cameras.removeLast()
    site.cameras[0].position = .init(x: .infinity, y: 0, z: 0)
    #expect(throws: SiteError.self) { try site.validate() }
}

@Test func savedSitesRoundTripWithoutPersistingLiveState() async throws {
    let folder = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
    defer { try? FileManager.default.removeItem(at: folder) }
    try FileManager.default.createDirectory(at: folder, withIntermediateDirectories: true)
    let model = folder.appendingPathComponent("room.usdz")
    // Store verifies package signature and size; the UI additionally parses USDZ.
    try Data([0x50, 0x4b, 0x03, 0x04, 1]).write(to: model)
    let store = SiteStore(directory: folder.appendingPathComponent("sites"))
    var saved = try await store.create(name: "Room", model: model)
    saved.site.cameras.append(
        SiteCamera(gatewayID: "org/device", sourceID: "camera-1", name: "Door")
    )
    try await store.save(saved.site)
    let loaded = try await store.load(id: saved.id)
    #expect(loaded.site == saved.site)
    #expect(try await store.list().count == 1)
    let invalid = folder.appendingPathComponent("invalid.usdz")
    try Data("not a model".utf8).write(to: invalid)
    await #expect(throws: SiteError.self) {
        try await store.create(name: "Invalid", model: invalid)
    }
    #expect(try await store.list().count == 1)
}

@Test func portableSitePreservesPlacementWithoutOverwritingExistingSite() async throws {
    let directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
    defer { try? FileManager.default.removeItem(at: directory) }
    let camera = SiteCamera(
        gatewayID: "cloud-v2/tenant/gateway",
        sourceID: "sensorlink:principal:video",
        name: "Entrance",
        position: .init(x: 2, y: 3, z: -1)
    )
    var original = Site(name: "Room", cameras: [camera])
    original.captureLocation = .init(
        position: .init(latitude: 52.37, longitude: 4.89, horizontalAccuracyMeters: 4.5, timestampUnixMilliseconds: 1700000000100),
        heading: .init(degrees: 0, reference: .trueNorth, accuracyDegrees: 3, timestampUnixMilliseconds: 1700000000200))
    let archive = try SiteArchive(site: original, model: Data([0x50, 0x4b, 0x03, 0x04, 1]))
    let bytes = try archive.data()
    let decoded = try SiteArchive(data: bytes)
    let store = SiteStore(directory: directory)
    let first = try await store.importArchive(decoded)
    let second = try await store.importArchive(decoded)
    #expect(first.id != second.id)
    #expect(first.site.cameras == original.cameras)
    #expect(first.site.modelRevision == original.modelRevision)
    #expect(first.site.captureLocation == original.captureLocation)
    #expect(try await store.archive(id: second.id).site.captureLocation == original.captureLocation)
    #expect(try await store.list().count == 2)
    #expect(throws: SiteError.self) { try SiteArchive(data: bytes.prefix(13)) }
    var corrupt = bytes
    corrupt[8] = 255
    #expect(throws: SiteError.self) { try SiteArchive(data: corrupt) }
}


@Test func siteGatewayIdentityIsTenantScopedAndRejectsMalformedSelectors() {
    let tenant = "5c9e14bb-49c0-4178-9cc5-493a151f9885"
    let asset = "fad6089a-06e8-4c7b-8c09-4bcbef67f387"
    let selector = "cloud://api.wendy.dev:443/tenant/\(tenant)/asset/\(asset)"
    #expect(SiteGatewayIdentity.cloud(selector: selector) == "cloud-v2/\(tenant)/\(asset)")
    #expect(SiteGatewayIdentity.cloud(selector: selector + "?token=private") == nil)
    #expect(SiteGatewayIdentity.cloud(selector: "cloud://user:password@api.wendy.dev/tenant/\(tenant)/asset/\(asset)") == nil)
    #expect(SiteGatewayIdentity.cloud(selector: "192.168.1.2:50052") == nil)
    #expect(SiteGatewayIdentity.cloud(selector: "cloud://api.wendy.dev/tenant/other/asset/\(asset)") == nil)
}

@Test func removingCapturePreservesModelAndPlacementsForRestoreAfterRestart() async throws {
    let directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
    defer { try? FileManager.default.removeItem(at: directory) }
    let store = SiteStore(directory: directory)
    let original = Site(name: "Bad capture", cameras: [SiteCamera(gatewayID: "gateway", sourceID: "camera", name: "Door", position: .init(x: 1, y: 2, z: 3))])
    let bytes = Data([0x50, 0x4b, 0x03, 0x04, 1])
    let capture = try await store.importArchive(SiteArchive(site: original, model: bytes))
    let other = try await store.importArchive(SiteArchive(site: Site(name: "Keep"), model: bytes))
    try await store.remove(id: capture.id)
    #expect(try await store.list().map(\.id) == [other.id])
    let reopened = SiteStore(directory: directory)
    #expect(try await reopened.removed().map(\.id) == [capture.id])
    let restored = try await reopened.restore(id: capture.id)
    #expect(restored.site == capture.site)
    #expect(try Data(contentsOf: restored.modelURL) == bytes)
    #expect(try await reopened.removed().isEmpty)
    #expect(try await reopened.list().count == 2)
    await #expect(throws: (any Error).self) { try await reopened.restore(id: capture.id) }
    #expect(try await reopened.load(id: other.id).site == other.site)
}

private func visualMapFixture(site: Site, model: Data) -> SiteVisualMap {
    var rows = [Float](repeating: 0, count: 120*131)
    for i in 0..<120 { rows[i*131] = Float(i)/100; rows[i*131+2] = 2; rows[i*131+3] = 32 }
    return SiteVisualMap(modelRevision: site.modelRevision, modelSHA256: SiteVisualMap.digest(model),
        capturedAt: Date(), frameCount: 3, landmarks: rows.withUnsafeBytes { Data($0) })
}

@Test func sharedTwinPreservesModelPlacementsAndVisualReferences() async throws {
    let directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
    defer { try? FileManager.default.removeItem(at: directory) }
    let camera = SiteCamera(gatewayID: "gateway", sourceID: "camera", name: "Entrance",
                            position: .init(x: 2, y: 3, z: -1))
    let site = Site(name: "Office / upstairs", cameras: [camera])
    let model = Data([0x50, 0x4b, 0x03, 0x04, 1])
    let map = visualMapFixture(site: site, model: model)
    let store = SiteStore(directory: directory)
    let saved = try await store.importArchive(SiteArchive(site: site, model: model, visualMap: map))
    let url = try #require(saved.visualMapURL)
    let binary = try Data(contentsOf: url)
    #expect(url.lastPathComponent == "visual-map.bin")
    #expect(binary.starts(with: Data("WENDYVM1".utf8)))
    #expect(binary.count < map.landmarks.count + 512)
    #expect(binary.suffix(map.landmarks.count) == map.landmarks)
    #expect(throws: (any Error).self) { try SiteVisualMap.decodeFile(Data(binary.dropLast(524))) }
    let first = try await store.shareArchive(id: saved.id)
    defer { try? FileManager.default.removeItem(at: first.deletingLastPathComponent()) }
    // Reopen a pre-binary site and export the same references.
    try JSONEncoder().encode(map).write(to: url.deletingLastPathComponent().appendingPathComponent("visual-map.json"))
    try FileManager.default.removeItem(at: url)
    let second = try await store.shareArchive(id: saved.id)
    defer { try? FileManager.default.removeItem(at: second.deletingLastPathComponent()) }
    #expect(first != second)
    #expect(try SiteArchive(data: Data(contentsOf: second)).visualMap?.landmarks == map.landmarks)
    #expect(first.lastPathComponent == "Office - upstairs.wendysite")
    let shared = try SiteArchive(data: Data(contentsOf: first))
    #expect(shared.site == saved.site)
    #expect(shared.model == model)
    #expect(shared.visualMap?.landmarks == map.landmarks)
    #expect(shared.visualMap?.modelRevision == saved.site.modelRevision)
    let received = try await store.importArchive(shared)
    #expect(received.id != saved.id)
    #expect(received.site.cameras == saved.site.cameras)
    #expect(try await store.load(id: saved.id).site == saved.site)
}

@Test func sharedTwinNamesStayWithinOnePortableFilename() {
    for name in ["../Room\\up:stairs\n", String(repeating: "🏠", count: 200), " . "] {
        let filename = SiteStore.shareFilename(name)
        #expect(!filename.contains("/"))
        #expect(!filename.contains("\\"))
        #expect(!filename.contains(":"))
        #expect(!filename.contains("\n"))
        #expect(filename.utf8.count < 255)
        #expect(filename.hasSuffix(".wendysite"))
    }
    #expect(SiteStore.shareFilename(" . ") == "Digital Twin.wendysite")
}

@Test func visualReferenceArchiveChecksExactModelAndRevision() throws {
    let site = Site(name: "References"), model = Data([0x50,0x4b,0x03,0x04,1])
    let map = visualMapFixture(site: site, model: model)
    let archive = try SiteArchive(site: site, model: model, visualMap: map)
    let bytes = try archive.data()
    #expect(bytes.prefix(8) == Data("WENDYST2".utf8))
    let decoded = try SiteArchive(data: bytes)
    #expect(decoded.visualMap?.landmarks == map.landmarks)
    #expect(decoded.visualMap?.modelRevision == site.modelRevision)
    var modified = model; modified.append(2)
    #expect(throws: (any Error).self) { try SiteArchive(site: site, model: modified, visualMap: map) }
    var other = site; other.replaceModel()
    #expect(throws: (any Error).self) { try SiteArchive(site: other, model: model, visualMap: map) }
    #expect(throws: (any Error).self) { try SiteArchive(data: Data(bytes.dropLast())) }
    var corrupt = bytes; corrupt[16] = 255
    #expect(throws: (any Error).self) { try SiteArchive(data: corrupt) }
    var trailing = bytes; trailing.append(0)
    #expect(throws: (any Error).self) { try SiteArchive(data: trailing) }
    let legacy = try SiteArchive(site: site, model: model).data()
    #expect(legacy.prefix(8) == Data("WENDYST1".utf8))
    #expect(try SiteArchive(data: legacy).visualMap == nil)
}

@Test func visualReferencesRejectMalformedValuesAndKeepRemovedCaptureRecoverable() async throws {
    let site = Site(name: "References"), model = Data([0x50,0x4b,0x03,0x04,1])
    var bad = visualMapFixture(site: site, model: model)
    var nan = Float.nan
    bad.landmarks.replaceSubrange(12..<16, with: withUnsafeBytes(of: &nan) { Data($0) })
    #expect(throws: (any Error).self) { try bad.validate(modelRevision: site.modelRevision, model: model) }
    let directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
    defer { try? FileManager.default.removeItem(at: directory) }
    let store = SiteStore(directory: directory)
    let map = visualMapFixture(site: site, model: model)
    let imported = try await store.importArchive(SiteArchive(site: site, model: model, visualMap: map))
    #expect(imported.site.id != site.id)
    #expect(imported.site.modelRevision == site.modelRevision)
    #expect(imported.visualMapURL != nil)
    try await store.remove(id: imported.id)
    let restored = try await store.restore(id: imported.id)
    let recovered = try await store.archive(id: restored.id)
    #expect(recovered.visualMap?.landmarks == map.landmarks)
    #expect(recovered.model == model)
}

@Test func scanCoordinateParserRejectsTruncationAndUnsupportedZip() {
    for size in [0, 4, 21, 22, 128] {
        #expect(throws: (any Error).self) { try SiteScanCoordinates.meshIdentities(Data(repeating: 0, count: size)) }
    }
}


// A 64×48 H.264 IDR fixture: upper half gray 40, lower half gray 210.
// Encoded with libx264 from a generated PGM; no external media is used.
@Test @MainActor func h264AlignmentUsesDecodedKeyframesAndClearsOnReset() async throws {
    let encoded = try #require(Data(base64Encoded: "AAAAAWdkEAqsuI9CAAADAAIAAAMAZAgAAAABaO4PLIsAAAEGBf//WtxF6b3m2Ui3lizYINkj7u94MjY0IC0gY29yZSAxNjUgcjMyMjIgYjM1NjA1YSAtIEguMjY0L01QRUctNCBBVkMgY29kZWMgLSBDb3B5bGVmdCAyMDAzLTIwMjUgLSBodHRwOi8vd3d3LnZpZGVvbGFuLm9yZy94MjY0Lmh0bWwgLSBvcHRpb25zOiBjYWJhYz0xIHJlZj0xIGRlYmxvY2s9MTowOjAgYW5hbHlzZT0weDM6MHgxMTMgbWU9aGV4IHN1Ym1lPTcgcHN5PTEgcHN5X3JkPTEuMDA6MC4wMCBtaXhlZF9yZWY9MCBtZV9yYW5nZT0xNiBjaHJvbWFfbWU9MSB0cmVsbGlzPTEgOHg4ZGN0PTEgY3FtPTAgZGVhZHpvbmU9MjEsMTEgZmFzdF9wc2tpcD0xIGNocm9tYV9xcF9vZmZzZXQ9LTIgdGhyZWFkcz0xIGxvb2thaGVhZF90aHJlYWRzPTEgc2xpY2VkX3RocmVhZHM9MCBucj0wIGRlY2ltYXRlPTEgaW50ZXJsYWNlZD0wIGJsdXJheV9jb21wYXQ9MCBjb25zdHJhaW5lZF9pbnRyYT0wIGJmcmFtZXM9MCB3ZWlnaHRwPTAga2V5aW50PTEga2V5aW50X21pbj0xIHNjZW5lY3V0PTQwIGludHJhX3JlZnJlc2g9MCByYz1jcmYgbWJ0cmVlPTAgY3JmPTIzLjAgcWNvbXA9MC42MCBxcG1pbj0wIHFwbWF4PTY5IHFwc3RlcD00IGlwX3JhdGlvPTEuNDAgYXE9MToxLjAwAIAAAAFliIQEv/73rd+BTa9vdWu6Vzi0l4gBBPOUAeIoDSTzHjfsH7y8VbleGQ=="))
    let decoder = H264AnnexBDecoder()
    let layer = AVSampleBufferDisplayLayer()
    decoder.attach(layer: layer)
    decoder.calibrationFrames.setBuffering(true)
    let start = Date()
    decoder.feed(encoded + Data([0,0,0,1,9,16,0,0,0,1,9,16]))
    let buffered = try #require(decoder.calibrationFrames.bufferedSequence)
    #expect(decoder.calibrationFrames.latest == nil)
    let lease = decoder.calibrationFrames.acquire()
    let deadline = ContinuousClock.now.advanced(by: .seconds(8))
    while decoder.calibrationFrames.latest == nil && ContinuousClock.now < deadline { try await Task.sleep(for: .milliseconds(50)) }
    let frame = try #require(decoder.calibrationFrames.latest)
    #expect(frame.width == 64 && frame.height == 48 && frame.codec == "H.264")
    #expect(frame.sequence == buffered)
    #expect(frame.received >= start)
    #expect(abs(Int(frame.gray[8*64+32])-40) <= 4)
    #expect(abs(Int(frame.gray[40*64+32])-210) <= 4)
    #expect(frame.isFresh(at: frame.received.addingTimeInterval(2)))
    #expect(!frame.isFresh(at: frame.received.addingTimeInterval(4)))
    #expect(!frame.isFresh(at: frame.received.addingTimeInterval(-1)))
    decoder.reset()
    #expect(decoder.calibrationFrames.latest == nil)
    decoder.feed(encoded + Data([0,0,0,1,9,16,0,0,0,1,9,16]))
    decoder.calibrationFrames.release(lease)
    decoder.calibrationFrames.setBuffering(false)
    try await Task.sleep(for: .milliseconds(200))
    #expect(decoder.calibrationFrames.latest == nil)
    decoder.detach(layer: layer)
}

@Suite struct SiteGatewayConnectionTests {
    let tenant = "5c9e14bb-49c0-4178-9cc5-493a151f9885"
    let device = "fad6089a-06e8-4c7b-8c09-4bcbef67f387"

    private var account: DeviceEnrollmentSnapshot {
        .init(enrolled: true, organizationID: tenant, organizationName: "", deviceID: device)
    }

    @Test func lanAndCloudRecognizeBothOldAndNewPlacements() throws {
        let cloud = "cloud-v2/\(tenant)/\(device)"
        let lan = try SiteGatewayIdentity.resolve(cloud: nil, enrollment: account, serial: "serial-1")
        let remote = try SiteGatewayIdentity.resolve(cloud: cloud, enrollment: account, serial: "serial-1")
        #expect(lan == remote)
        #expect(lan.id == cloud)
        for saved in [cloud, "hardware-v1/\(tenant)/serial-1"] {
            #expect(SiteGatewayIdentity.matches(saved, current: lan.id, aliases: lan.aliases))
        }
        for saved in ["", "hardware-v1/other/serial-1", "hardware-v1/\(tenant)/serial-2", "cloud-v2/\(tenant)/other"] {
            #expect(!SiteGatewayIdentity.matches(saved, current: lan.id, aliases: lan.aliases))
        }
        #expect(!SiteGatewayIdentity.matches(cloud, current: "", aliases: lan.aliases))
    }

    @Test func unavailableHardwareDoesNotHideEnrolledGateway() throws {
        let gateway = try SiteGatewayIdentity.resolve(cloud: nil, enrollment: account, serial: nil)
        #expect(gateway.id == "cloud-v2/\(tenant)/\(device)")
        #expect(gateway.aliases == [gateway.id])
        #expect(try SiteGatewayIdentity.resolve(cloud: gateway.id, enrollment: nil, serial: nil) == gateway)
        #expect(throws: WendyError.self) {
            try SiteGatewayIdentity.resolve(cloud: nil, enrollment: nil, serial: "serial-1")
        }
    }

    @Test func legacyAndUnenrolledGatewaysRetainHardwareIdentity() throws {
        let legacy = DeviceEnrollmentSnapshot(enrolled: true, organizationID: "42", organizationName: "")
        #expect(try SiteGatewayIdentity.resolve(cloud: nil, enrollment: legacy, serial: "serial-1").id == "hardware-v1/42/serial-1")
        let unenrolled = DeviceEnrollmentSnapshot(enrolled: false, organizationID: "", organizationName: "")
        #expect(try SiteGatewayIdentity.resolve(cloud: nil, enrollment: unenrolled, serial: "serial-1").id == "hardware-v1//serial-1")
        #expect(throws: WendyError.self) {
            try SiteGatewayIdentity.resolve(cloud: "cloud-v2/\(tenant)/other", enrollment: account, serial: "serial-1")
        }
    }

    @Test func alignmentAcceptsVerifiedAliasButRejectsChangedSession() throws {
        let gateway = try SiteGatewayIdentity.resolve(cloud: nil, enrollment: account, serial: "serial-1")
        let camera = SiteCamera(gatewayID: "hardware-v1/\(tenant)/serial-1", sourceID: "camera", name: "Door")
        let site = StoredSite(site: Site(name: "Room", cameras: [camera]), modelURL: URL(fileURLWithPath: "/room.usdz"))
        let request = SiteAlignmentRequest(site: site, camera: camera, gatewayID: gateway.id, session: 42, gatewayAliases: gateway.aliases)
        #expect(request.isCurrent(session: 42))
        #expect(!request.isCurrent(session: 43))
        #expect(!request.isCurrent(session: 0))
        let unrelated = SiteAlignmentRequest(site: site, camera: camera, gatewayID: "other", session: 42)
        #expect(!unrelated.isCurrent(session: 42))
    }
}

private actor CachedRoomServer {
    struct Room: Encodable {
        var hasModel = true
        var hasVisualMap = true
        var sources: [String: UInt64]?
        var site: Site
        var revision: UInt64 = 1
        var model: Data?
        var visualMap: SiteVisualMap?
        var points: [SitePoint] = []
        var removed = false
    }
    private var room: Room
    private var paths: [String] = []
    init(site: Site, sources: [String: UInt64]? = nil) {
        let bytes = Data([0x50, 0x4b, 0x03, 0x04, 1])
        room = Room(sources: sources, site: site, model: bytes, visualMap: SiteVisualMap(
            modelRevision: site.modelRevision, modelSHA256: SiteVisualMap.digest(bytes), capturedAt: Date(),
            frameCount: 1, landmarks: Data(count: 120 * 131 * 4)))
    }
    func fetch(_ request: URLRequest) throws -> (Data, URLResponse) {
        let url = request.url!
        paths.append(url.path)
        if request.httpMethod == "PUT" {
            struct Update: Decodable { var site: Site; var revision: UInt64; var removed: Bool; var model: Data?; var visualMap: SiteVisualMap? }
            let data = try #require(request.httpBody)
            let fields = try #require(JSONSerialization.jsonObject(with: data) as? [String: Any])
            let update = try JSONDecoder().decode(Update.self, from: data)
            guard update.revision == room.revision else {
                return (Data(), HTTPURLResponse(url: url, statusCode: 409, httpVersion: nil, headerFields: nil)!)
            }
            if url.deletingLastPathComponent().lastPathComponent == "frames" {
                #expect(url.path == "/v1/rooms/\(room.site.id.uuidString.lowercased())/frames/\(update.site.modelRevision.uuidString.lowercased())")
                let model: Data = try #require(update.model)
                room.model = model
                room.visualMap = update.visualMap
                room.hasVisualMap = update.visualMap != nil
                room.points = []
            } else {
                #expect(Set(fields.keys) == ["site", "revision", "removed"])
                #expect(url.lastPathComponent == room.site.id.uuidString.lowercased())
            }
            room.site = update.site
            room.removed = update.removed
            room.revision += 1
        }
        var response = room
        if url.path.hasSuffix("/state") { response.model = nil; response.visualMap = nil }
        return (try JSONEncoder().encode(response), HTTPURLResponse(url: url, statusCode: 200, httpVersion: nil, headerFields: nil)!)
    }
    func takePaths() -> [String] { defer { paths = [] }; return paths }
    func updateObservations() { room.revision += 1; room.points = [SitePoint(x: 1, y: 2, z: 3)] }
    func changeModelRevision() {
        room.site.replaceModel()
        let revision = room.site.modelRevision
        room.visualMap?.modelRevision = revision
        room.revision += 1
    }
}

#if os(macOS)
@Test func robotRoomFollowsConfirmedFrame() async throws {
    let base = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
    defer { try? FileManager.default.removeItem(at: base) }
    let office = Site(name: "Office"), hall = Site(name: "Hall")
    let officeServer = CachedRoomServer(site: office, sources: ["go2:dog": 90, "go2:other": 999])
    let hallServer = CachedRoomServer(site: hall, sources: ["go2:dog": 100])
    let endpoint = URL(string: "http://127.0.0.1/")!
    let frame = "\(office.id)/\(office.modelRevision)".lowercased()
    for (snapshot, expected) in [
        (#"{"Aligned":true,"Disconnected":false,"Frame":"\#(frame)"}"#, Optional(office.id)),
        (#"{"Aligned":false,"Disconnected":false,"Frame":"","SuggestedFrame":"\#(frame)"}"#, nil),
        (#"{"Aligned":true,"Disconnected":true,"Frame":"\#(frame)"}"#, nil),
        (#"{"Aligned":true,"Disconnected":false,"Frame":"\#(office.id)/\#(UUID())"}"#, nil),
        ("", nil)
    ] {
        let store = SiteStore(directory: base, endpoint: endpoint) { request in
            let url = try #require(request.url)
            if url.path == "/v1/robot" {
                let body = try JSONDecoder().decode([String: String].self, from: try #require(request.httpBody))
                #expect(body == ["Operation": "observe", "Serial": "dog"])
                let reply = snapshot.isEmpty ? "robot observation is not available\n" : "{\"Snapshot\":\(snapshot)}"
                return (Data(reply.utf8), HTTPURLResponse(url: url, statusCode: snapshot.isEmpty ? 400 : 200, httpVersion: nil, headerFields: nil)!)
            }
            let server = url.path.contains(office.id.uuidString.lowercased()) ? officeServer : hallServer
            return try await server.fetch(request)
        }
        let rooms = try await [store.load(id: office.id), store.load(id: hall.id)]
        let preference = try await store.robotRoom(serial: "dog", among: rooms)
        #expect(preference?.id == expected)
    }
}

#endif

@Test func remoteRoomAssetsSurviveReopenButNeverReplaceCurrentState() async throws {
    let base = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
    defer { try? FileManager.default.removeItem(at: base) }
    let site = Site(name: "Room")
    let server = CachedRoomServer(site: site)
    let endpoint = URL(string: "http://127.0.0.1:12345/")!
    let directory = SiteStore.remoteCacheDirectory(base: base, gatewayID: "tenant-a/device-a")
    let route = "/v1/rooms/" + site.id.uuidString.lowercased()
    func reopen(_ folder: URL) -> SiteStore {
        SiteStore(directory: folder, endpoint: endpoint, fetch: { try await server.fetch($0) })
    }
    let first = try await reopen(directory).load(id: site.id)
    #expect(await server.takePaths() == [route + "/state", route])
    #expect(first.visualMapURL != nil)
    await server.updateObservations()
    let next = try await reopen(directory).load(id: site.id)
    #expect(await server.takePaths() == [route + "/state"])
    #expect(next.revision == 2)
    #expect(next.points.first?.x == 1)
    #expect(next.modelURL == first.modelURL)
    let model = try Data(contentsOf: next.modelURL)
    let map = try SiteVisualMap.read(next.visualMapURL!, revision: site.modelRevision, model: model)
    #expect(map.modelSHA256 == SiteVisualMap.digest(model))

    // A corrupt model or map, missing file, or an incomplete manifest must
    // download the immutable assets again; the repaired cache must work later.
    let folder = first.modelURL.deletingLastPathComponent()
    for (name, remove) in [("model.usdz", false), (SiteVisualMap.filename, false), (SiteVisualMap.filename, true), ("assets.json", true)] {
        let file = folder.appendingPathComponent(name)
        if remove { try FileManager.default.removeItem(at: file) }
        else { try Data("corrupt".utf8).write(to: file, options: .atomic) }
        _ = try await reopen(directory).load(id: site.id)
        #expect(await server.takePaths() == [route + "/state", route])
        _ = try await reopen(directory).load(id: site.id)
        #expect(await server.takePaths() == [route + "/state"])
    }

    let other = SiteStore.remoteCacheDirectory(base: base, gatewayID: "tenant-b/device-a")
    #expect(other != directory)
    _ = try await reopen(other).load(id: site.id)
    #expect(await server.takePaths() == [route + "/state", route])
    await server.changeModelRevision()
    let changed = try await reopen(directory).load(id: site.id)
    #expect(await server.takePaths() == [route + "/state", route])
    #expect(changed.modelURL != first.modelURL)
    #expect(changed.site.modelRevision != site.modelRevision)
    _ = try SiteVisualMap.read(changed.visualMapURL!, revision: changed.site.modelRevision, model: Data(contentsOf: changed.modelURL))
}

@Test func renameRoomPreservesScanAndConcurrentEdits() async throws {
    let directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
    defer { try? FileManager.default.removeItem(at: directory) }
    var site = Site(name: "Scan", cameras: [SiteCamera(gatewayID: "gateway", sourceID: "door", name: "Door")])
    let server = CachedRoomServer(site: site)
    let store = SiteStore(directory: directory, endpoint: URL(string: "http://localhost")!,
                          fetch: { try await server.fetch($0) })
    let original = try await store.load(id: site.id)
    for name in ["   ", String(repeating: "a", count: 201)] {
        await #expect(throws: SiteError.self) { try await store.renameRoom(id: site.id, to: name) }
    }
    await server.updateObservations()
    await #expect(throws: WendyError.self) { try await store.renameRoom(id: site.id, to: "Stale edit") }
    let refreshed = try await store.load(id: site.id)
    #expect(refreshed.site.name == "Scan")
    let renamed = try await store.renameRoom(id: site.id, to: "  Workshop  ")
    site.name = "Workshop"
    #expect(renamed.site == site)
    #expect(renamed.points == refreshed.points)
    #expect(renamed.revision == refreshed.revision + 1)
    #expect(renamed.modelURL == original.modelURL)
    #expect(renamed.visualMapURL == original.visualMapURL)
    #expect(try await store.load(id: site.id).site == site)
}

@Test func replacingRoomScanRetainsIdentityAndChecksOriginalRevision() async throws {
    let directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
    defer { try? FileManager.default.removeItem(at: directory) }
    let camera = SiteCamera(gatewayID: "gateway", sourceID: "door", name: "Door", position: SitePoint(x: 2, y: 1, z: 0))
    let site = Site(name: "Workshop", cameras: [camera])
    let server = CachedRoomServer(site: site)
    let store = SiteStore(directory: directory, endpoint: URL(string: "http://localhost")!,
                          fetch: { try await server.fetch($0) })
    let original = try await store.load(id: site.id)
    let current = try await store.renameRoom(id: original.id, to: "West workshop")
    var scan = Site(name: "Phone scan", metresPerModelUnit: 0.1)
    scan.captureLocation = SiteCaptureLocation(position: .init(latitude: 52, longitude: 5, horizontalAccuracyMeters: 3, timestampUnixMilliseconds: 10), heading: nil)
    let model = Data([0x50, 0x4b, 0x03, 0x04, 2])
    let map = SiteVisualMap(modelRevision: scan.modelRevision, modelSHA256: SiteVisualMap.digest(model), capturedAt: Date(),
                            frameCount: 1, landmarks: Data(count: 120 * 131 * 4))
    let archive = try SiteArchive(site: scan, model: model, visualMap: map)
    await #expect(throws: (any Error).self) { try await store.replaceScan(in: original, with: archive) }
    let updated = try await store.replaceScan(in: current, with: archive)
    #expect(updated.id == current.id && updated.site.name == current.site.name)
    #expect(updated.site.modelRevision != current.site.modelRevision && updated.revision == current.revision + 1)
    #expect(updated.site.captureLocation == scan.captureLocation && updated.site.metresPerModelUnit == 0.1)
    #expect(updated.site.cameras.first?.id == camera.id && updated.site.cameras.first?.position == nil)
    #expect(updated.modelURL != current.modelURL && updated.points.isEmpty)
    let mapURL = try #require(updated.visualMapURL)
    _ = try SiteVisualMap.read(mapURL, revision: updated.site.modelRevision, model: model)
}
