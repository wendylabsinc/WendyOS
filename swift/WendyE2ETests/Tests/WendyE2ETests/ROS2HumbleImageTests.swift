import Foundation
import Testing

@Suite struct ROS2HumbleImageTests {
    @Test func requiresOneImageAndOneLinuxARM64Child() throws {
        let digest = "sha256:da735406a84643be3ad3fe3b8ff4888683ac38457c97f14f8099cb8567dd2ec6"
        let entry = "owned media " + digest
        let header = "REF TYPE DIGEST\n"
        #expect(try ROS2HumbleImage.imageDigest(header + entry, image: "owned") == digest)
        #expect(throws: (any Error).self) { try ROS2HumbleImage.imageDigest(header + entry, image: "other") }
        #expect(throws: (any Error).self) {
            try ROS2HumbleImage.imageDigest(header + entry + "\n" + entry, image: "owned")
        }
        let arm: [String: Any] = ["digest": digest, "platform": ["os": "linux", "architecture": "arm64"]]
        let other: [String: Any] = ["digest": digest, "platform": ["os": "linux", "architecture": "amd64"]]
        #expect(try ROS2HumbleImage.arm64Child(["config": [:]]) == nil)
        #expect(try ROS2HumbleImage.arm64Child(["manifests": [other, arm]]) == digest)
        #expect(throws: (any Error).self) { try ROS2HumbleImage.arm64Child(["manifests": [other]]) }
        #expect(throws: (any Error).self) { try ROS2HumbleImage.arm64Child(["manifests": [arm, arm]]) }
    }

    @Test func refusesTruncatedBaseAndIncompletePackageInventory() throws {
        let config: [String: Any] = ["os": "linux", "architecture": "arm64", "rootfs": ["diff_ids": ["one"]]]
        #expect(throws: (any Error).self) { try ROS2HumbleImage.verifyBase(config) }
        let rows = ROS2HumbleImage.packages.map { $0 + " 1.0 arm64 install ok installed" }
        try ROS2HumbleImage.verifyPackages(rows.joined(separator: "\n"))
        #expect(throws: (any Error).self) {
            try ROS2HumbleImage.verifyPackages(rows.dropLast().joined(separator: "\n"))
        }
        let wrong = rows.map { $0.replacingOccurrences(of: "arm64", with: "amd64") }.joined(separator: "\n")
        #expect(throws: (any Error).self) { try ROS2HumbleImage.verifyPackages(wrong) }
    }
}
