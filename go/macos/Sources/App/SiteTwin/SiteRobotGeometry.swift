import Foundation
@preconcurrency import SceneKit

enum SiteRobotGeometry {
    struct ChairFootprint: Sendable {
        var minX, maxX, minZ, maxZ: Double
        func contains(x: Double, z: Double) -> Bool {
            x >= minX && x <= maxX && z >= minZ && z <= maxZ
        }
    }

    struct DoorSwing: Sendable {
        var ax, az, bx, bz, radius, minY, maxY: Double
        func contains(x: Double, y: Double, z: Double) -> Bool {
            guard y >= minY && y <= maxY else { return false }
            return hypot(x-ax, z-az) <= radius || hypot(x-bx, z-bz) <= radius
        }
    }

    struct ReferenceExclusions: Sendable {
        var chairs: [ChairFootprint]
        var doors: [DoorSwing]
        func contains(x: Double, y: Double, z: Double) -> Bool {
            chairs.contains { $0.contains(x: x, z: z) } || doors.contains { $0.contains(x: x, y: y, z: z) }
        }
    }

    private static func isDoor(_ node: SCNNode) -> Bool {
        var ancestor: SCNNode? = node
        while let current = ancestor {
            if current.name?.hasPrefix("Door") == true { return true }
            ancestor = current.parent
        }
        return false
    }

    // RoomPlan does not record hinge side or opening direction. Exclude saved
    // localization references in either possible sweep, at door height only.
    // This never removes live LiDAR obstacles or declares any floor clear.
    static func referenceExclusions(_ url: URL, scale: Double) throws -> ReferenceExclusions {
        let chairs = try chairGeometry(url, scale: scale).references
        let scene = try SCNScene(url: url, options: [.checkConsistency: true, .convertToYUp: true, .convertUnitsToMeters: 1.0])
        scene.rootNode.scale = SCNVector3(scale, scale, scale)
        var doors: [DoorSwing] = []
        scene.rootNode.enumerateChildNodes { node, _ in
            guard node.geometry != nil, isDoor(node) else { return }
            let (low, high) = node.boundingBox
            let alongX = high.x-low.x >= high.z-low.z
            let midX = (low.x+high.x)/2, midZ = (low.z+high.z)/2
            let a = node.convertPosition(SCNVector3(alongX ? low.x : midX, low.y, alongX ? midZ : low.z), to: nil)
            let b = node.convertPosition(SCNVector3(alongX ? high.x : midX, low.y, alongX ? midZ : high.z), to: nil)
            let top = node.convertPosition(SCNVector3(midX, high.y, midZ), to: nil)
            let width = hypot(Double(b.x-a.x), Double(b.z-a.z))
            guard width.isFinite, width > 0.1 else { return }
            doors.append(DoorSwing(ax: Double(a.x), az: Double(a.z), bx: Double(b.x), bz: Double(b.z), radius: width+0.15,
                                   minY: Double(min(a.y, b.y))-0.1, maxY: Double(top.y)+0.1))
        }
        return ReferenceExclusions(chairs: chairs, doors: doors)
    }

    private static func isChair(_ node: SCNNode) -> Bool {
        var ancestor: SCNNode? = node
        while let current = ancestor {
            if current.name?.hasPrefix("Chair") == true { return true }
            ancestor = current.parent
        }
        return false
    }

    static func chairGeometry(_ url: URL, scale: Double) throws -> (references: [ChairFootprint], volumes: [RobotChairVolume]) {
        guard scale.isFinite, scale > 0 else { throw WendyError(message: "Invalid room scale.") }
        let scene = try SCNScene(url: url, options: [.checkConsistency: true, .convertToYUp: true, .convertUnitsToMeters: 1.0])
        scene.rootNode.scale = SCNVector3(scale, scale, scale)
        var result: [ChairFootprint] = []
        var volumes: [RobotChairVolume] = []
        scene.rootNode.enumerateChildNodes { node, _ in
            guard node.geometry != nil, isChair(node) else { return }
            let (low, high) = node.boundingBox
            var points: [SCNVector3] = []
            for x in [low.x, high.x] {
                for y in [low.y, high.y] {
                    for z in [low.z, high.z] { points.append(node.convertPosition(SCNVector3(x, y, z), to: nil)) }
                }
            }
            // Upright RoomPlan boxes have two horizontal edges. Keep their
            // orientation and measured vertical extent for torso overlap checks.
            let origin = points[0], alongX = points[4], alongY = points[2], alongZ = points[1]
            let dx = Double(alongX.x-origin.x), dz = Double(alongX.z-origin.z)
            let ex = Double(alongZ.x-origin.x), ez = Double(alongZ.z-origin.z)
            let length = hypot(dx, dz), width = hypot(ex, ez)
            if length > 0, width > 0, abs(alongY.y-origin.y) > 0,
               abs(alongX.y-origin.y) < 0.001, abs(alongZ.y-origin.y) < 0.001,
               hypot(Double(alongY.x-origin.x), Double(alongY.z-origin.z)) < 0.001,
               abs(dx*ex + dz*ez) < 0.001*length*width {
                volumes.append(RobotChairVolume(x: Double(origin.x) + (dx+ex)/2, z: Double(origin.z) + (dz+ez)/2,
                                                yaw: atan2(-dz, dx), halfLength: length/2, halfWidth: width/2,
                                                bottom: Double(min(origin.y, alongY.y)), top: Double(max(origin.y, alongY.y))))
            }
            // The seat box does not bound the backrest. Exclude references in
            // its horizontal footprint at every height, with 15 cm for overhang.
            result.append(ChairFootprint(minX: points.map { Double($0.x) }.min()! - 0.15,
                                         maxX: points.map { Double($0.x) }.max()! + 0.15,
                                         minZ: points.map { Double($0.z) }.min()! - 0.15,
                                         maxZ: points.map { Double($0.z) }.max()! + 0.15))
        }
        return (result, volumes)
    }

    static func load(_ url: URL, scale: Double) async throws -> [Double] {
        try await BlockingWork.run(on: .global(qos: .userInitiated)) {
            try triangles(url, scale: scale)
        }
    }

    static func semantic(_ url: URL, scale: Double) async throws -> SiteRobotGeometryPacket {
        try await BlockingWork.run(on: .global(qos: .userInitiated)) {
            SiteRobotGeometryPacket(architecture: try triangles(url, scale: scale), furniture: try triangles(url, scale: scale, furnitureOnly: true),
                                    chairs: try chairGeometry(url, scale: scale).volumes)
        }
    }

    static func excludedLandmarks(model: URL, revision: UUID) async throws -> [Int]? {
        try await BlockingWork.run(on: .global(qos: .userInitiated)) {
            let url = model.deletingLastPathComponent().appendingPathComponent("visual-map.json")
            guard FileManager.default.fileExists(atPath: url.path) else { return nil }
            let map = try SiteVisualMap.read(url, revision: revision, model: Data(contentsOf: model))
            return excludedLandmarks(in: map, exclusions: try referenceExclusions(model, scale: 1))
        }
    }

    static func excludedLandmarks(in map: SiteVisualMap, exclusions: ReferenceExclusions) -> [Int] {
        map.landmarks.withUnsafeBytes { raw in
            (0..<map.count).filter { index in
                let offset = index * 131 * MemoryLayout<Float>.size
                func coordinate(_ axis: Int) -> Double {
                    Double(raw.loadUnaligned(fromByteOffset: offset + axis * MemoryLayout<Float>.size, as: Float.self))
                }
                return exclusions.contains(x: coordinate(0), y: coordinate(1), z: coordinate(2))
            }
        }
    }

    static func triangles(_ url: URL, scale: Double, furnitureOnly: Bool = false) throws -> [Double] {
        guard scale.isFinite, scale > 0 else { throw WendyError(message: "Invalid room scale.") }
        let scene = try SCNScene(url: url, options: [.checkConsistency: true, .convertToYUp: true, .convertUnitsToMeters: 1.0])
        scene.rootNode.scale = SCNVector3(scale, scale, scale)
        var result: [Double] = []
        var failure: Error?
        scene.rootNode.enumerateChildNodes { node, stop in
            do {
                guard let geometry = node.geometry else { return }
                // RoomPlan exports movable objects separately from architecture.
                // Keep these separate so the matcher can give them weaker weight.
                var isFurniture = false
                var ancestor: SCNNode? = node
                while let current = ancestor {
                    if current.name == "Object_grp" { isFurniture = true }
                    ancestor = current.parent
                }
                guard isFurniture == furnitureOnly else { return }
                // A RoomPlan chair box may describe only the seat. Its omitted
                // back, open legs and movable position make it an unreliable
                // height/direction target. This affects localization only;
                // navigation obstacles still come from the live LiDAR grid.
                if isFurniture && isChair(node) { return }
                // Doors can move as well; retain the surrounding wall/opening.
                if isDoor(node) { return }
                guard let source = geometry.sources(for: .vertex).first,
                      source.usesFloatComponents, source.componentsPerVector >= 3,
                      [4, 8].contains(source.bytesPerComponent), source.vectorCount <= 1_000_000,
                      source.dataOffset >= 0, source.dataStride >= source.bytesPerComponent*3 else {
                    throw WendyError(message: "This room uses unsupported vertex data.")
                }
                let positions = try source.data.withUnsafeBytes { bytes -> [SCNVector3] in
                    try (0..<source.vectorCount).map { i in
                        let offset = source.dataOffset + i*source.dataStride
                        guard offset <= bytes.count-source.bytesPerComponent*3 else { throw WendyError(message: "Incomplete room vertices.") }
                        func component(_ axis: Int) -> Double {
                            let at = offset+axis*source.bytesPerComponent
                            return source.bytesPerComponent == 4 ? Double(bytes.loadUnaligned(fromByteOffset: at, as: Float.self)) : bytes.loadUnaligned(fromByteOffset: at, as: Double.self)
                        }
                        return node.convertPosition(SCNVector3(component(0), component(1), component(2)), to: nil)
                    }
                }
                for element in geometry.elements {
                    guard element.primitiveType == .triangles else { continue }
                    guard [1,2,4].contains(element.bytesPerIndex), element.primitiveCount <= 100_000,
                          result.count/9+element.primitiveCount <= 100_000,
                          element.data.count >= element.primitiveCount*3*element.bytesPerIndex else {
                        throw WendyError(message: "This room mesh is too complex for local scan matching.")
                    }
                    try element.data.withUnsafeBytes { bytes in
                        for i in 0..<(element.primitiveCount*3) {
                            let offset = i*element.bytesPerIndex
                            let index: Int
                            switch element.bytesPerIndex {
                            case 1: index = Int(bytes.loadUnaligned(fromByteOffset: offset, as: UInt8.self))
                            case 2: index = Int(bytes.loadUnaligned(fromByteOffset: offset, as: UInt16.self))
                            default: index = Int(bytes.loadUnaligned(fromByteOffset: offset, as: UInt32.self))
                            }
                            guard positions.indices.contains(index) else { throw WendyError(message: "Invalid room triangle.") }
                            let p = positions[index]
                            result.append(contentsOf: [Double(p.x), Double(p.y), Double(p.z)])
                        }
                    }
                }
            } catch { failure = error; stop.pointee = true }
        }
        if let failure { throw failure }
        guard !result.isEmpty || furnitureOnly else { throw WendyError(message: "The room has no triangle geometry to match.") }
        return result
    }
}
