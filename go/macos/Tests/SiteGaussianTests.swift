import AppKit
import Metal
@preconcurrency import SceneKit
import Testing
import simd

@testable import WendyDesktop

@Suite @MainActor struct SiteGaussianTests {
    /// An offset camera looking at a textured wall with a nearer blue panel.
    /// Ray/plane intersections independently supply the truth for a third view.
    private func keyframe(eyeX: Float) -> SiteColorKeyframe {
        let w = 80
        let h = 60
        let focal: Float = 72
        var rgba = [UInt8](repeating: 255, count: w * h * 4)
        var depths = [UInt16](repeating: 0, count: w * h)
        for y in 0..<h {
            for x in 0..<w {
                let dx = (Float(x) - 40) / focal
                let dy = (Float(y) - 30) / focal
                let panel = abs(eyeX + dx * 0.8) < 0.075 && abs(dy * 0.8) < 0.14
                let z: Float = panel ? 0.8 : 1.4
                let left = eyeX + dx * z < 0
                let i = y * w + x
                depths[i] = UInt16((z * 1000).rounded()).littleEndian
                rgba[4 * i] = !panel && left ? 235 : 20
                rgba[4 * i + 1] = !panel && !left ? 235 : 20
                rgba[4 * i + 2] = panel ? 235 : 20
            }
        }
        return SiteColorKeyframe(
            width: w,
            height: h,
            timestamp: Double(eyeX) + 1,
            intrinsics: SIMD4(focal, focal, 40, 30),
            opticalToRoom: [
                SIMD4(1, 0, 0, 0), SIMD4(0, -1, 0, 0), SIMD4(0, 0, -1, 0), SIMD4(eyeX, 0, 0, 1),
            ],
            rgba: Data(rgba),
            depthMM: depths.withUnsafeBytes { Data($0) }
        )
    }

    @Test func capturedAppearanceSurvivesSiteImportAndRendersFromAnUnseenView() async throws {
        let folder = FileManager.default.temporaryDirectory.appendingPathComponent(
            UUID().uuidString
        )
        try FileManager.default.createDirectory(at: folder, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: folder) }
        let recording = SiteColorRecording()
        try recording.append(keyframe(eyeX: -0.15))
        try recording.append(keyframe(eyeX: 0.15))
        let splats = try SiteGaussianFit.reconstruct(frames: recording.frames)
        #expect(splats.contains { $0.rgb.z > 0.8 && abs($0.center.z + 0.8) < 0.01 })
        #expect(splats.contains { $0.rgb.x > 0.8 && abs($0.center.z + 1.4) < 0.01 })

        let room = SCNScene()
        let box = SCNNode(geometry: SCNBox(width: 1, height: 1, length: 1, chamferRadius: 0))
        box.name = "Wall"
        room.rootNode.addChildNode(box)
        let original = folder.appendingPathComponent("room.usdz")
        #expect(room.write(to: original, options: nil, delegate: nil, progressHandler: nil))
        #expect(try SiteGaussianLayer.read(from: original).isEmpty)
        let originalBytes = try Data(contentsOf: original)
        let packed = try SiteGaussianLayer.pack(splats, in: originalBytes)
        let package = try SiteUSDZ(packed)
        let layerRange = try #require(package.members[SiteGaussianLayer.path])
        #expect(layerRange.lowerBound % 64 == 0)
        let before = try SiteUSDZ(originalBytes)
        for (path, range) in before.members {
            let after = try #require(package.members[path])
            #expect(packed[after] == originalBytes[range])
        }

        let site = Site(name: "RGB-D fixture")
        let archive = try SiteArchive(site: site, model: packed)
        let store = SiteStore(directory: folder.appendingPathComponent("import"))
        let saved = try await store.importArchive(SiteArchive(data: archive.data()))
        let reexport = try await store.archive(id: saved.id)
        #expect(reexport.model == packed)
        let result = try SiteGaussianLayer.read(from: saved.modelURL)
        #expect(result.count == splats.count)
        let mesh = try SCNScene(url: saved.modelURL, options: [.checkConsistency: true])
        #expect(mesh.rootNode.childNode(withName: "Wall", recursively: true) != nil)

        let device = try #require(MTLCreateSystemDefaultDevice())
        let gaussian = try SiteGaussianRenderer(splats: result, device: device)
        let scene = SCNScene()
        scene.background.contents = NSColor.black
        scene.rootNode.addChildNode(gaussian.node)
        let camera = SCNNode()
        camera.camera = SCNCamera()
        camera.camera?.zNear = 0.01
        camera.camera?.zFar = 10
        scene.rootNode.addChildNode(camera)
        let renderer = SCNRenderer(device: device, options: nil)
        renderer.scene = scene
        renderer.pointOfView = camera
        renderer.delegate = gaussian
        let image = renderer.snapshot(
            atTime: 0,
            with: CGSize(width: 200, height: 150),
            antialiasingMode: .none
        )
        let tiff = try #require(image.tiffRepresentation)
        let pixels = try #require(NSBitmapImageRep(data: tiff))
        // The near panel occludes the red/green wall at the center of the held-out view.
        for (x, expected) in [(58, 0), (100, 2), (142, 1)] {
            let color = try #require(pixels.colorAt(x: x, y: 75)?.usingColorSpace(.sRGB))
            let channels = [color.redComponent, color.greenComponent, color.blueComponent]
            #expect(channels[expected] > 0.6)
            #expect(channels[(expected + 1) % 3] < 0.4)
            #expect(channels[(expected + 2) % 3] < 0.4)
        }
    }
}
