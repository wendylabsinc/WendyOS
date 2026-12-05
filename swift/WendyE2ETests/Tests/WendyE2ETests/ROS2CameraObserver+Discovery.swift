import Foundation
import WendyE2ETesting
import WendyE2EWorkspace

extension ROS2CameraObserver {
    func findCamera(within timeout: Duration) async throws {
        let deadline = ContinuousClock.now + timeout
        var polls = 0
        var sightings = 0
        var count = 0
        let key = Data(("graph=host:lo;domain=42;topic=" + topic).utf8).base64EncodedString()
        let stableID = "ros2:" + key.replacingOccurrences(of: "+", with: "-")
            .replacingOccurrences(of: "/", with: "_").replacingOccurrences(of: "=", with: "")
        while ContinuousClock.now < deadline {
            let time = ContinuousClock.now.duration(to: deadline).components
            let bytes = try await listCameras(timeout: max(1, Int(time.seconds) + (time.attoseconds > 0 ? 1 : 0)))
            guard FixtureJSONSyntax.problem(in: bytes) == nil else { throw CocoaError(.fileReadCorruptFile) }
            let listing = try JSONSerialization.jsonObject(with: bytes, options: [.fragmentsAllowed])
            guard let rows = listing is NSNull ? [] : listing as? [[String: Any]] else {
                throw CocoaError(.fileReadCorruptFile)
            }
            polls += 1
            count = rows.count
            let matches = rows.filter { $0["topic"] as? String == topic }
            guard let row = matches.first else {
                try await Task.sleep(for: .milliseconds(400))
                continue
            }
            sightings += 1
            guard matches.count == 1, row["transport"] as? Int == 4, row["online"] as? Bool == true,
                let id = row["id"] as? Int, (128...199).contains(id), row["stable_id"] as? String == stableID
            else { throw DiscoveryError("Wrong or duplicated ROS camera for " + topic) }
            if row["path"] == nil || row["path"] is NSNull || row["path"] as? String == "" {
                try await Task.sleep(for: .milliseconds(200))
                continue
            }
            guard row["path"] as? String == "/dev/video\(id)" else { throw DiscoveryError("Unexpected camera path") }
            let node = try await cli.run(
                executable: "/usr/bin/env",
                arguments: [
                    "python3", "-BI", ROS2PerceptionProject.sourceDirectory.appendingPathComponent("loopback.py").path,
                    "verify-node", directory.appendingPathComponent("binding.json").path, String(id), topic,
                ],
                timeoutSeconds: 10, requireUTF8: true
            )
            try node.requireSuccess()
            let identity = Data(node.stdout.utf8)
            _ = try WendyFixtureJSON.object(identity)
            let camera = try JSONSerialization.data(withJSONObject: row, options: [.sortedKeys])
            try identity.write(to: directory.appendingPathComponent("video-node.json"), options: .withoutOverwriting)
            try camera.write(to: directory.appendingPathComponent("camera.json"), options: .withoutOverwriting)
            return
        }
        throw DiscoveryError(
            "No usable public camera for \(topic): \(polls) polls, \(sightings) matching topic responses, \(count) cameras in final list"
        )
    }

    private struct DiscoveryError: Error, CustomStringConvertible {
        let description: String
        init(_ text: String) { description = text }
    }
}
