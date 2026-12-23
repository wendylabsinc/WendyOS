import Foundation
import simd
import zlib

/// RoomPlan produces a single-disk, uncompressed USDZ. Preserve every original
/// member and its offset when inserting an unreferenced appearance layer.
struct SiteUSDZ {
    let data: Data
    let members: [String: Range<Int>]
    private let directory: Range<Int>
    private let end: Int

    init(_ data: Data) throws {
        guard data.count >= 22, data.count <= SiteStore.maximumModelBytes else {
            throw SiteError.invalidModel
        }
        func u16(_ i: Int) -> Int { Int(data[i]) | Int(data[i + 1]) << 8 }
        func u32(_ i: Int) -> Int { u16(i) | u16(i + 2) << 16 }
        guard
            let end = stride(from: data.count - 22, through: max(0, data.count - 65557), by: -1)
                .first(where: {
                    u32($0) == 0x0605_4b50 && $0 + 22 + u16($0 + 20) == data.count
                }), u16(end + 4) == 0, u16(end + 6) == 0, u16(end + 8) == u16(end + 10),
            (1...2048).contains(u16(end + 10)), u32(end + 16) + u32(end + 12) == end
        else { throw SiteError.invalidModel }
        let start = u32(end + 16)
        var cursor = start
        var members = [String: Range<Int>]()
        for _ in 0..<u16(end + 10) {
            guard cursor + 46 <= end, u32(cursor) == 0x0201_4b50 else {
                throw SiteError.invalidModel
            }
            let size = u32(cursor + 24)
            let nameLength = u16(cursor + 28)
            let local = u32(cursor + 42)
            let next = cursor + 46 + nameLength + u16(cursor + 30) + u16(cursor + 32)
            guard next <= end, u16(cursor + 8) & 1 == 0, u16(cursor + 10) == 0,
                u32(cursor + 20) == size,
                local + 30 <= start, u32(local) == 0x0403_4b50, u16(local + 26) == nameLength,
                let name = String(
                    data: data[(cursor + 46)..<(cursor + 46 + nameLength)],
                    encoding: .utf8
                ),
                members[name] == nil
            else { throw SiteError.invalidModel }
            let offset = local + 30 + nameLength + u16(local + 28)
            guard offset + size <= start,
                data[(local + 30)..<(local + 30 + nameLength)]
                    == data[(cursor + 46)..<(cursor + 46 + nameLength)]
            else { throw SiteError.invalidModel }
            members[name] = offset..<offset + size
            cursor = next
        }
        guard cursor == end else { throw SiteError.invalidModel }
        self.data = data
        self.members = members
        self.end = end
        self.directory = start..<end
    }

    func adding(_ payload: Data, named path: String) throws -> Data {
        let name = Data(path.utf8)
        guard members[path] == nil, members.count < 2048, name.count <= 1024,
            payload.count <= SiteStore.maximumModelBytes
        else { throw SiteError.invalidModel }
        let local = directory.lowerBound
        // Four bytes for a ZIP extra-field header, followed by alignment padding.
        let padding = (64 - (local + 30 + name.count + 4) % 64) % 64
        let extra = 4 + padding
        let size = UInt32(payload.count)
        let checksum = payload.withUnsafeBytes {
            UInt32(crc32(0, $0.bindMemory(to: UInt8.self).baseAddress, UInt32($0.count)))
        }
        var result = Data(data.prefix(local))
        result.le32(0x0403_4b50)
        result.le16(20)
        result.le16(0)
        result.le16(0)
        result.le32(0)
        result.le32(checksum)
        result.le32(size)
        result.le32(size)
        result.le16(UInt16(name.count))
        result.le16(UInt16(extra))
        result.append(name)
        result.le16(0x1986)
        result.le16(UInt16(padding))
        result.append(Data(repeating: 0, count: padding))
        result.append(payload)
        let newDirectory = result.count
        result.append(data[directory])
        result.le32(0x0201_4b50)
        result.le16(20)
        result.le16(20)
        result.le16(0)
        result.le16(0)
        result.le32(0)
        result.le32(checksum)
        result.le32(size)
        result.le32(size)
        result.le16(UInt16(name.count))
        result.le16(0)
        result.le16(0)
        result.le16(0)
        result.le16(0)
        result.le32(0)
        result.le32(UInt32(local))
        result.append(name)
        let directorySize = result.count - newDirectory
        let count = UInt16(members.count + 1)
        result.le32(0x0605_4b50)
        result.le16(0)
        result.le16(0)
        result.le16(count)
        result.le16(count)
        result.le32(UInt32(directorySize))
        result.le32(UInt32(newDirectory))
        result.append(data[(end + 20)...])
        guard result.count <= SiteStore.maximumModelBytes else { throw SiteError.tooLarge }
        return result
    }
}

extension Data {
    fileprivate mutating func le16(_ n: UInt16) {
        Swift.withUnsafeBytes(of: n.littleEndian) { append(contentsOf: $0) }
    }
    fileprivate mutating func le32(_ n: UInt32) {
        Swift.withUnsafeBytes(of: n.littleEndian) { append(contentsOf: $0) }
    }
}

enum SiteGaussianLayer {
    static let path = "Wendy/Appearance.usda"
    // The default USD layer stays the RoomPlan mesh. Generic USD readers may
    // ignore this custom attribute; older Wendy archives still round-trip it.
    private static let prefix = Data(
        "#usda 1.0\n\ndef Scope \"WendyAppearance\" {\n    custom string gaussianXYZNormalSigmaRGBv1 = \""
            .utf8
    )
    private static let suffix = Data("\"\n}\n".utf8)
    private static let stride = 24

    @concurrent static func fit(frames: [URL], in model: Data) async throws -> Data {
        try pack(SiteGaussianFit.reconstruct(frames: frames), in: model)
    }

    static func pack(_ splats: [SiteGaussian], in model: Data) throws -> Data {
        guard !splats.isEmpty else { return model }
        guard splats.count <= SiteGaussianFit.maximumCount else { throw SiteError.tooLarge }
        var bytes = Data(capacity: splats.count * stride)
        for s in splats {
            for i in 0..<3 { bytes.le32(s.center[i].bitPattern) }
            for i in 0..<3 {
                bytes.le16(
                    UInt16(bitPattern: Int16(clamping: Int((s.normal[i] * 32767).rounded())))
                )
            }
            bytes.le16(UInt16(clamping: Int((s.sigma * 10000).rounded())))
            for i in 0..<3 { bytes.append(UInt8(clamping: Int((s.rgb[i] * 255).rounded()))) }
            bytes.append(0)
        }
        return try SiteUSDZ(model).adding(prefix + bytes.base64EncodedData() + suffix, named: path)
    }

    static func read(from model: URL) throws -> [SiteGaussian] {
        let archive = try SiteUSDZ(Data(contentsOf: model, options: .mappedIfSafe))
        guard let range = archive.members[path] else { return [] }
        let payload = archive.data[range]
        guard payload.count > prefix.count + suffix.count, payload.starts(with: prefix),
            payload.suffix(suffix.count) == suffix,
            payload.count <= prefix.count + suffix.count + SiteGaussianFit.maximumCount * stride * 4
                / 3,
            let bytes = Data(base64Encoded: payload.dropFirst(prefix.count).dropLast(suffix.count)),
            bytes.count.isMultiple(of: stride)
        else { throw SiteError.invalidModel }
        return try bytes.withUnsafeBytes { raw in
            var result: [SiteGaussian] = []
            result.reserveCapacity(bytes.count / stride)
            for i in Swift.stride(from: 0, to: bytes.count, by: stride) {
                func f(_ offset: Int) -> Float {
                    Float(
                        bitPattern: UInt32(
                            littleEndian: raw.loadUnaligned(
                                fromByteOffset: i + offset,
                                as: UInt32.self
                            )
                        )
                    )
                }
                func n(_ offset: Int) -> Float {
                    Float(
                        Int16(
                            littleEndian: raw.loadUnaligned(
                                fromByteOffset: i + offset,
                                as: Int16.self
                            )
                        )
                    ) / 32767
                }
                let p = SIMD3(f(0), f(4), f(8))
                let normal = SIMD3(n(12), n(14), n(16))
                let sigma =
                    Float(
                        UInt16(
                            littleEndian: raw.loadUnaligned(fromByteOffset: i + 18, as: UInt16.self)
                        )
                    ) / 10000
                guard p.x.isFinite, p.y.isFinite, p.z.isFinite, simd_length(p) < 1000,
                    (0.99...1.01).contains(simd_length(normal)), (0.001...0.2).contains(sigma)
                else { throw SiteError.invalidModel }
                result.append(
                    SiteGaussian(
                        center: p,
                        normal: normal,
                        sigma: sigma,
                        rgb: SIMD3(Float(raw[i + 20]), Float(raw[i + 21]), Float(raw[i + 22])) / 255
                    )
                )
            }
            return result
        }
    }
}
