import Foundation
import simd

/// A depth-constrained 3D Gaussian: two equal tangent deviations and a thinner
/// deviation along the surface normal. Color is fitted from overlapping views.
struct SiteGaussian: Sendable {
    var center: SIMD3<Float>
    var normal: SIMD3<Float>
    var sigma: Float
    var rgb: SIMD3<Float>
}

struct SiteColorKeyframe: Codable, Sendable {
    let width: Int, height: Int
    let timestamp: Double
    let intrinsics: SIMD4<Float>  // fx, fy, cx, cy at depth resolution
    let opticalToRoom: [SIMD4<Float>]
    let rgba: Data
    let depthMM: Data  // little-endian uint16; zero is missing or low confidence

    static func read(_ url: URL) throws -> Self {
        let frame = try PropertyListDecoder().decode(Self.self, from: Data(contentsOf: url))
        guard (3...1024).contains(frame.width), (3...1024).contains(frame.height),
            frame.depthMM.count == frame.width * frame.height * 2,
            frame.rgba.count == frame.width * frame.height * 4,
            frame.opticalToRoom.count == 4,
            frame.opticalToRoom.allSatisfy({ simd_length($0) < 1000 }),
            frame.intrinsics.x >= 1, frame.intrinsics.y >= 1,
            simd_length(frame.intrinsics) < 100_000
        else {
            throw SiteError.invalidSite
        }
        return frame
    }

    func roomPoint(x: Int, y: Int, depth: Float) -> SIMD3<Float> {
        let cameraX = (Float(x) - intrinsics.z) * depth / intrinsics.x
        let cameraY = (Float(y) - intrinsics.w) * depth / intrinsics.y
        let t = opticalToRoom
        let p = t[3] + t[0] * cameraX + t[1] * cameraY + t[2] * depth
        return SIMD3(p.x, p.y, p.z)
    }

    func depth(in bytes: UnsafeRawBufferPointer, at index: Int) -> Float {
        Float(UInt16(littleEndian: bytes.loadUnaligned(fromByteOffset: index * 2, as: UInt16.self)))
            / 1000
    }

}

enum SiteGaussianFit {
    static let maximumCount = 100_000
    private static let initialCell: Float = 0.035

    private struct Mean {
        var center = SIMD3<Float>.zero
        var normal = SIMD3<Float>.zero
        var rgb = SIMD3<Float>.zero
        var sigma: Float = 0
        var weight: Float = 0
    }

    /// Fit centers, tangent planes and diffuse color to measured RGB-D samples
    /// in a common metric frame. Grazing and distant measurements get less weight.
    static func reconstruct(frames: [URL]) throws -> [SiteGaussian] {
        var cells = [SIMD3<Int32>: Mean]()
        var cell = initialCell
        for url in frames {
            try Task.checkCancellation()
            let frame = try SiteColorKeyframe.read(url)
            let position = frame.opticalToRoom[3]
            let eye = SIMD3(position.x, position.y, position.z)
            frame.depthMM.withUnsafeBytes { depths in
                frame.rgba.withUnsafeBytes { colors in
                    let bytes = colors.bindMemory(to: UInt8.self)
                    for y in stride(from: 1, to: frame.height - 1, by: 2) {
                        for x in stride(from: 1, to: frame.width - 1, by: 2) {
                            let i = y * frame.width + x
                            let z = frame.depth(in: depths, at: i)
                            guard (0.25...6).contains(z) else { continue }
                            let zx = frame.depth(in: depths, at: i + 1)
                            let zy = frame.depth(in: depths, at: i + frame.width)
                            guard abs(zx - z) < 0.05, abs(zy - z) < 0.05 else { continue }
                            let p = frame.roomPoint(x: x, y: y, depth: z)
                            let cross = simd_cross(
                                frame.roomPoint(x: x + 1, y: y, depth: zx) - p,
                                frame.roomPoint(x: x, y: y + 1, depth: zy) - p
                            )
                            guard simd_length_squared(cross) > 1e-14 else { continue }
                            var n = simd_normalize(cross)
                            let ray = simd_normalize(eye - p)
                            if simd_dot(n, ray) < 0 { n = -n }
                            let weight = max(0.05, simd_dot(n, ray)) / max(1, z * z)
                            if cells.count >= maximumCount {
                                cell *= 2
                                // Preserve late viewpoints in large scans by merging earlier
                                // samples onto a coarser grid rather than dropping new space.
                                var merged = [SIMD3<Int32>: Mean]()
                                for old in cells.values {
                                    let key = SIMD3<Int32>(floor(old.center / (old.weight * cell)))
                                    var combined = merged[key] ?? Mean()
                                    combined.center += old.center
                                    combined.normal +=
                                        simd_dot(combined.normal, old.normal) < 0
                                        ? -old.normal : old.normal
                                    combined.rgb += old.rgb
                                    combined.sigma += old.sigma
                                    combined.weight += old.weight
                                    merged[key] = combined
                                }
                                cells = merged
                            }
                            let key = SIMD3<Int32>(floor(p / cell))
                            var mean = cells[key] ?? Mean()
                            if simd_dot(n, mean.normal) < 0 { n = -n }
                            let c =
                                SIMD3(
                                    Float(bytes[4 * i]),
                                    Float(bytes[4 * i + 1]),
                                    Float(bytes[4 * i + 2])
                                ) / 255
                            mean.center += weight * p
                            mean.normal += weight * n
                            mean.rgb += weight * c
                            mean.sigma +=
                                weight * min(0.10, max(cell * 0.68, z * 2 / frame.intrinsics.x))
                            mean.weight += weight
                            cells[key] = mean
                        }
                    }
                }
            }
        }
        var splats = [SiteGaussian]()
        var indices = [SIMD3<Int32>: Int]()
        for (key, mean) in cells {
            indices[key] = splats.count
            splats.append(
                SiteGaussian(
                    center: mean.center / mean.weight,
                    normal: simd_normalize(mean.normal),
                    sigma: min(0.2, max(cell * 0.68, mean.sigma / mean.weight)),
                    rgb: mean.rgb / mean.weight
                )
            )
        }
        try refineColors(&splats, indices: indices, cell: cell, frames: frames)
        return splats
    }

    /// Fit overlapping splats against the input colors. Depth selects the visible
    /// surface for each pixel, so a wall cannot borrow the color of an occluder.
    private static func refineColors(
        _ splats: inout [SiteGaussian],
        indices: [SIMD3<Int32>: Int],
        cell: Float,
        frames: [URL]
    ) throws {
        let neighbors: [SIMD3<Int32>] = [
            .zero, SIMD3(1, 0, 0), SIMD3(-1, 0, 0), SIMD3(0, 1, 0),
            SIMD3(0, -1, 0), SIMD3(0, 0, 1), SIMD3(0, 0, -1),
        ]
        for url in frames {
            try Task.checkCancellation()
            let frame = try SiteColorKeyframe.read(url)
            var contributors = [(Int, Float)]()
            frame.depthMM.withUnsafeBytes { depths in
                frame.rgba.withUnsafeBytes { rgba in
                    let rgb = rgba.bindMemory(to: UInt8.self)
                    for y in stride(from: 2, to: frame.height, by: 4) {
                        for x in stride(from: 2, to: frame.width, by: 4) {
                            let i = frame.width * y + x
                            let z = frame.depth(in: depths, at: i)
                            guard z > 0 else { continue }
                            let p = frame.roomPoint(x: x, y: y, depth: z)
                            let key = SIMD3<Int32>(floor(p / cell))
                            var estimate = SIMD3<Float>.zero
                            var weight: Float = 0
                            contributors.removeAll(keepingCapacity: true)
                            for offset in neighbors {
                                guard let index = indices[key &+ offset] else { continue }
                                let s = splats[index]
                                let delta = (p - s.center) / s.sigma
                                let normalDistance = simd_dot(delta, s.normal)
                                let squared =
                                    simd_length_squared(delta) + 24 * normalDistance
                                    * normalDistance
                                guard squared < 9 else { continue }
                                let w = exp(-0.5 * squared)
                                estimate += w * s.rgb
                                weight += w
                                contributors.append((index, w))
                            }
                            guard weight > 0.1 else { continue }
                            let observed =
                                SIMD3(
                                    Float(rgb[4 * i]),
                                    Float(rgb[4 * i + 1]),
                                    Float(rgb[4 * i + 2])
                                ) / 255
                            let residual = observed - estimate / weight
                            for (index, w) in contributors {
                                splats[index].rgb = simd_clamp(
                                    splats[index].rgb + (0.25 * w / weight) * residual,
                                    SIMD3(repeating: 0),
                                    SIMD3(repeating: 1)
                                )
                            }
                        }
                    }
                }
            }
        }
    }
}

/// Keep capture memory bounded. Only one downsampled color/depth pair is
/// decoded at a time during fitting. Raw camera frames never enter the archive.
final class SiteColorRecording {
    private let folder = FileManager.default.temporaryDirectory.appendingPathComponent(
        UUID().uuidString
    )
    private(set) var frames: [URL] = []

    func append(_ frame: SiteColorKeyframe) throws {
        if frames.isEmpty {
            try FileManager.default.createDirectory(at: folder, withIntermediateDirectories: true)
        }
        let url = folder.appendingPathComponent("\(frames.count).plist")
        let encoder = PropertyListEncoder()
        encoder.outputFormat = .binary
        try encoder.encode(frame).write(to: url, options: .atomic)
        frames.append(url)
    }

    deinit { try? FileManager.default.removeItem(at: folder) }
}
