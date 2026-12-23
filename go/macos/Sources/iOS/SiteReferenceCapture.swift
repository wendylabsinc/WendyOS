#if os(iOS)
import ARKit
import Accelerate
import Foundation
import Observation
import simd

@Observable @MainActor
final class SiteReferenceCapture {
    let engine = SiteLocalizationEngine()
    var landmarkCount = 0
    var message = "Looking for LiDAR depth…"
    let colors = SiteColorRecording()
    private var frames = 0
    private var lastTransform: simd_float4x4?
    private var interrupted = false
    private var stopped = false
    private(set) var captureError: Error?
    var hasColorFrames: Bool { !colors.frames.isEmpty && !interrupted }

    func stop() { stopped = true }

    func run(session: ARSession) async {
        while !Task.isCancelled && !stopped {
            if frames >= 200 { message = "Visual reference frame limit reached"; return }
            // Copy in a synchronous scope so no ARFrame or camera/depth pixel
            // buffer survives the await while SIFT runs on the worker queue.
            if let sample = autoreleasepool(invoking: { nextReference(session: session) }) {
                do {
                    if let color = sample.color {
                        do { try colors.append(color) }
                        catch { captureError = error; throw error }
                    }
                    let count = try await engine.add(sample.reference)
                    guard !Task.isCancelled, !stopped else { return }
                    landmarkCount = count
                    frames += 1
                    lastTransform = sample.transform
                    message = landmarkCount >= 12000
                        ? "Updating visual references from new viewpoints"
                        : "\(landmarkCount) visual references"
                } catch { message = error.localizedDescription; return }
            }
            if interrupted { message = "Tracking was interrupted. Restart this scan for camera alignment."; return }
            do { try await Task.sleep(for: .milliseconds(600)) } catch { return }
        }
    }

    private func nextReference(session: ARSession) -> (reference: SiteReferenceFrame, color: SiteColorKeyframe?, transform: simd_float4x4)? {
        guard let frame = session.currentFrame else { return nil }
        guard case .normal = frame.camera.trackingState else {
            // A relocalization may change the world frame. Do not mix landmarks
            // from coordinate frames we cannot reconcile.
            if frames > 0 || !colors.frames.isEmpty, case .limited(.relocalizing) = frame.camera.trackingState { interrupted = true }
            return nil
        }
        guard !interrupted else { return nil }
        let transform = frame.camera.transform
        let moved = lastTransform.map { simd_distance($0.columns.3, transform.columns.3) > 0.12 || simd_dot($0.columns.2, transform.columns.2) < 0.985 } ?? true
        guard moved, let reference = Self.copy(frame) else { return nil }
        return (reference, Self.colorKeyframe(frame, reference: reference), transform)
    }

    func snapshot(model: Data, revision: UUID) async throws -> SiteVisualMap {
        guard !interrupted else { throw SiteLocalizationError.coordinateMismatch }
        return try await engine.snapshot(model: model, revision: revision)
    }

    private static func colorKeyframe(_ frame: ARFrame, reference: SiteReferenceFrame) -> SiteColorKeyframe? {
        let image = frame.capturedImage
        let format = CVPixelBufferGetPixelFormatType(image)
        let full = format == kCVPixelFormatType_420YpCbCr8BiPlanarFullRange
        guard full || format == kCVPixelFormatType_420YpCbCr8BiPlanarVideoRange,
              CVPixelBufferGetPlaneCount(image) == 2,
              CVPixelBufferLockBaseAddress(image, .readOnly) == kCVReturnSuccess else { return nil }
        defer { CVPixelBufferUnlockBaseAddress(image, .readOnly) }
        guard let yPlane = CVPixelBufferGetBaseAddressOfPlane(image, 0)?.assumingMemoryBound(to: UInt8.self),
              let uvPlane = CVPixelBufferGetBaseAddressOfPlane(image, 1)?.assumingMemoryBound(to: UInt8.self) else { return nil }
        let matrix = CVBufferCopyAttachment(image, kCVImageBufferYCbCrMatrixKey, nil) as? String
        let hd = matrix == kCVImageBufferYCbCrMatrix_ITU_R_709_2 as String
        let width = reference.depthWidth, height = reference.depthHeight
        let iw = CVPixelBufferGetWidthOfPlane(image, 0), ih = CVPixelBufferGetHeightOfPlane(image, 0)
        let ys = CVPixelBufferGetBytesPerRowOfPlane(image, 0), uvs = CVPixelBufferGetBytesPerRowOfPlane(image, 1)
        var rgba = [UInt8](repeating: 255, count: width*height*4)
        var mm = [UInt16](repeating: 0, count: width*height)
        func byte(_ value: Float) -> UInt8 { UInt8(clamping: Int(value.rounded())) }
        for y in 0..<height {
            let iy = (2*y+1)*ih/(2*height)
            for x in 0..<width {
                let i = y*width+x, z = reference.depth[i]
                guard reference.confidence[i] >= 2, (0.25...6).contains(z) else { continue }
                mm[i] = UInt16((z*1000).rounded()).littleEndian
                let ix = (2*x+1)*iw/(2*width)
                let luma = Float(yPlane[iy*ys+ix])
                let light = full ? luma : (luma-16)*255/219
                let chroma = (iy/2)*uvs + (ix/2)*2
                let cb = (Float(uvPlane[chroma])-128)*(full ? 1 : 255/224)
                let cr = (Float(uvPlane[chroma+1])-128)*(full ? 1 : 255/224)
                rgba[4*i] = byte(light + (hd ? 1.5748 : 1.402)*cr)
                rgba[4*i+1] = byte(light - (hd ? 0.187324 : 0.344136)*cb - (hd ? 0.468124 : 0.714136)*cr)
                rgba[4*i+2] = byte(light + (hd ? 1.8556 : 1.772)*cb)
            }
        }
        let k = frame.camera.intrinsics
        let sx = Float(width)/Float(iw), sy = Float(height)/Float(ih)
        let t = frame.camera.transform.columns
        return SiteColorKeyframe(width: width, height: height, timestamp: frame.timestamp,
            intrinsics: SIMD4(k[0,0]*sx, k[1,1]*sy, (k[2,0]+0.5)*sx-0.5, (k[2,1]+0.5)*sy-0.5),
            opticalToRoom: [t.0, -t.1, -t.2, t.3], rgba: Data(rgba), depthMM: mm.withUnsafeBytes { Data($0) })
    }

    private static func copy(_ frame: ARFrame) -> SiteReferenceFrame? {
        guard let depth = frame.sceneDepth, let confidence = depth.confidenceMap else { return nil }
        let image = frame.capturedImage, depthBuffer = depth.depthMap
        CVPixelBufferLockBaseAddress(image, .readOnly)
        CVPixelBufferLockBaseAddress(depthBuffer, .readOnly)
        CVPixelBufferLockBaseAddress(confidence, .readOnly)
        defer {
            CVPixelBufferUnlockBaseAddress(image, .readOnly)
            CVPixelBufferUnlockBaseAddress(depthBuffer, .readOnly)
            CVPixelBufferUnlockBaseAddress(confidence, .readOnly)
        }
        guard CVPixelBufferGetPlaneCount(image) >= 1,
              let imageBase = CVPixelBufferGetBaseAddressOfPlane(image, 0),
              let depthBase = CVPixelBufferGetBaseAddress(depthBuffer),
              let confidenceBase = CVPixelBufferGetBaseAddress(confidence) else { return nil }
        let iw = CVPixelBufferGetWidthOfPlane(image, 0), ih = CVPixelBufferGetHeightOfPlane(image, 0)
        let scale = min(1, 960.0/Double(max(iw, ih)))
        let w = Int(Double(iw)*scale), h = Int(Double(ih)*scale)
        let dw = CVPixelBufferGetWidth(depthBuffer), dh = CVPixelBufferGetHeight(depthBuffer)
        guard dw == CVPixelBufferGetWidth(confidence), dh == CVPixelBufferGetHeight(confidence), dw <= 1024, dh <= 1024 else { return nil }
        var gray = Data(count: w*h)
        var source = vImage_Buffer(data: imageBase, height: vImagePixelCount(ih), width: vImagePixelCount(iw), rowBytes: CVPixelBufferGetBytesPerRowOfPlane(image, 0))
        let status = gray.withUnsafeMutableBytes { raw in
            var target = vImage_Buffer(data: raw.baseAddress, height: vImagePixelCount(h), width: vImagePixelCount(w), rowBytes: w)
            return vImageScale_Planar8(&source, &target, nil, vImage_Flags(kvImageHighQualityResampling))
        }
        guard status == kvImageNoError else { return nil }
        var depths = [Float](), confidences = [UInt8]()
        depths.reserveCapacity(dw*dh); confidences.reserveCapacity(dw*dh)
        for y in 0..<dh {
            depths.append(contentsOf: UnsafeBufferPointer(start: depthBase.advanced(by: y*CVPixelBufferGetBytesPerRow(depthBuffer)).assumingMemoryBound(to: Float.self), count: dw))
            confidences.append(contentsOf: UnsafeBufferPointer(start: confidenceBase.advanced(by: y*CVPixelBufferGetBytesPerRow(confidence)).assumingMemoryBound(to: UInt8.self), count: dw))
        }
        let k = frame.camera.intrinsics
        var optical = frame.camera.transform
        optical.columns.1 *= -1; optical.columns.2 *= -1
        let transform = (0..<4).flatMap { col in (0..<4).map { row in Double(optical[col][row]) } }
        return SiteReferenceFrame(gray: gray, width: w, height: h, depth: depths, confidence: confidences,
            depthWidth: dw, depthHeight: dh,
            intrinsics: [Double(k[0][0])*Double(w)/Double(iw), Double(k[1][1])*Double(h)/Double(ih), Double(k[2][0])*Double(w)/Double(iw), Double(k[2][1])*Double(h)/Double(ih)], opticalToWorld: transform)
    }
}
#endif
