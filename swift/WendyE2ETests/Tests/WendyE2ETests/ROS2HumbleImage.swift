import Foundation
import WendyE2ETesting

/// Check the deployed image's uncompressed base, even if the registry recompressed its layers.
enum ROS2HumbleImage {
    static let base = "sha256:7bea3d9aa2483d3ca34c8e30d921b79273b0913bd7dc64bebf51d082b5d107e4"
    static let baseFingerprint = "sha256:26a2b6217d742f39e84303f9afa0ceef72f29df0d1a1ba6be2e0089e3fe48eae"
    static let packages = [
        "ros-humble-rclpy", "ros-humble-sensor-msgs", "ros-humble-std-msgs", "ros-humble-ros2bag",
        "ros-humble-rosbag2-py", "ros-humble-rosbag2-storage-default-plugins",
        "ros-humble-rmw-cyclonedds-cpp",
    ]

    static func imageDigest(_ listing: String, image: String) throws -> String {
        let rows = listing.split(whereSeparator: \.isNewline).dropFirst().map {
            $0.split(whereSeparator: \.isWhitespace)
        }.filter { $0.first == Substring(image) }
        guard rows.count == 1, let row = rows.first, row.count >= 3 else {
            throw ROS2ServiceProcesses.Invalid("Expected one private image named " + image)
        }
        let digest = String(row[2])
        try NativeTutorialImage.requireDigest(digest)
        return digest
    }

    static func arm64Child(_ document: [String: Any]) throws -> String? {
        guard let manifests = document["manifests"] else { return nil }
        guard let rows = manifests as? [[String: Any]] else {
            throw ROS2ServiceProcesses.Invalid("Malformed image index")
        }
        let matches = rows.filter { row in
            let platform = row["platform"] as? [String: Any]
            return platform?["os"] as? String == "linux" && platform?["architecture"] as? String == "arm64"
        }
        guard matches.count == 1, let digest = matches.first?["digest"] as? String else {
            throw ROS2ServiceProcesses.Invalid("Expected one Linux ARM64 image")
        }
        try NativeTutorialImage.requireDigest(digest)
        return digest
    }

    static func verifyBase(_ config: [String: Any]) throws {
        guard config["os"] as? String == "linux", config["architecture"] as? String == "arm64",
            let root = config["rootfs"] as? [String: Any], let layers = root["diff_ids"] as? [String],
            try NativeTutorialImage.digest(Data(layers.prefix(10).joined(separator: "\n").utf8)) == baseFingerprint
        else { throw ROS2ServiceProcesses.Invalid("Runtime layers differ from the locked ARM64 Humble base") }
    }

    static func verifyPackages(_ installed: String) throws {
        let rows = installed.split(whereSeparator: \.isNewline)
        guard rows.count == packages.count,
            rows.allSatisfy({ $0.hasSuffix(" arm64 install ok installed") })
        else { throw ROS2ServiceProcesses.Invalid("Missing ARM64 ROS packages") }
    }
}
