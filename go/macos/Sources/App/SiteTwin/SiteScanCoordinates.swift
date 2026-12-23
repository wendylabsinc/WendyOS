import Foundation
import SceneKit
import simd

/// RoomPlan's USDZ export may change coordinate conventions. Accept a reference
/// map only when identified exported meshes retain the AR scan transforms.
enum SiteScanCoordinates {
    static func verify(model: URL, transforms: [UUID: simd_float4x4]) throws {
        let data = try Data(contentsOf: model)
        let names = try meshIdentities(data)
        let scene = try SCNScene(url: model, options: [.convertToYUp: true, .convertUnitsToMeters: 1.0])
        var checked = Set<UUID>()
        var mismatch = false
        scene.rootNode.enumerateChildNodes { node, _ in
            guard node.geometry != nil, let name = node.name, let id = names[name], let expected = transforms[id] else { return }
            let actual = node.simdWorldTransform
            for column in 0..<4 {
                if simd_length(actual[column] - expected[column]) > 0.01 { mismatch = true }
            }
            checked.insert(id)
        }
        guard !mismatch, checked.count >= 3 else { throw SiteLocalizationError.coordinateMismatch }
    }

    // USDZ is an uncompressed ZIP. Read bounded members in memory, never extract
    // paths or follow links. Reject unsupported archive variants.
    static func meshIdentities(_ data: Data) throws -> [String: UUID] {
        func fail() -> SiteLocalizationError { .coordinateMismatch }
        let archive = try SiteUSDZ(data)
        var total = 0
        let uuidPattern = try NSRegularExpression(pattern: #"string UUID = "([0-9A-Fa-f-]+)""#)
        let meshPattern = try NSRegularExpression(pattern: #"def Mesh "([^"]+)""#)
        var result: [String: UUID] = [:]
        for (name, range) in archive.members where name.hasSuffix(".usda") && name != SiteGaussianLayer.path {
            total += range.count
            guard total <= 16*1024*1024, let text = String(data: data[range], encoding: .utf8) else { throw fail() }
            let ns = text as NSString, range = NSRange(location: 0, length: ns.length)
            if let idMatch = uuidPattern.firstMatch(in: text, range: range),
               let mesh = meshPattern.firstMatch(in: text, range: range),
               let id = UUID(uuidString: ns.substring(with: idMatch.range(at: 1))) {
                let meshName = ns.substring(with: mesh.range(at: 1))
                guard result[meshName] == nil else { throw fail() }
                result[meshName] = id
            }
        }
        return result
    }
}
