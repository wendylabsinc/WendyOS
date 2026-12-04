import Foundation
import Testing
import WendyE2ETesting

struct ROS2CameraObserver {
    let cli: WendyE2ESession
    let topic: String
    let directory: URL

    init(_ cli: WendyE2ESession, app: String) throws {
        self.cli = cli
        self.topic = "/p" + app.suffix(12) + "/image_raw"
        let work = try #require(cli.workingDirectory)
        self.directory = URL(fileURLWithPath: work).appendingPathComponent(app + "/perception")
    }

    private func read(_ name: String) throws -> Data {
        try Data(contentsOf: directory.appendingPathComponent(name))
    }

    private func save(_ data: Data, _ name: String) throws {
        try data.write(to: directory.appendingPathComponent(name), options: .withoutOverwriting)
    }

    // Keep every public field when comparing unrelated cameras and the restored listing.
    private func inventory(timeout: Int = 15) async throws -> Data {
        let listing = try await cli.run(
            executable: "/usr/bin/env",
            arguments: [
                "wendy", "--device", "127.0.0.1:50051", "device", "camera", "list", "--json",
            ],
            timeoutSeconds: timeout,
            requireUTF8: true
        )
        try listing.requireSuccess()
        let rows = try Self.rows(Data(listing.stdout.utf8)).sorted {
            ($0["id"] as? Int ?? 0) < ($1["id"] as? Int ?? 0)
        }
        return try Self.encode(rows)
    }

    private static func rows(_ data: Data) throws -> [[String: Any]] {
        try #require(JSONSerialization.jsonObject(with: data) as? [[String: Any]])
    }

    private static func encode(_ rows: [[String: Any]]) throws -> Data {
        try JSONSerialization.data(withJSONObject: rows, options: [.sortedKeys])
    }

    func recordBaseline() async throws {
        let initial = try await inventory()
        let rows = try Self.rows(initial)
        try #require(!rows.contains { $0["topic"] as? String == topic })
        try save(initial, "initial-cameras.json")
    }

    private struct Camera: Decodable {
        let id, transport: Int
        let online: Bool
        let path, stableID, topic: String

        enum CodingKeys: String, CodingKey {
            case path, topic, id, transport, online
            case stableID = "stable_id"
        }
    }

    func watch(helper: String) async throws {
        try await cli.sh("\(helper) find-camera")
        let camera = try JSONDecoder().decode(Camera.self, from: read("camera.json"))
        try #require(camera.topic == topic)
        let baseline = try read("initial-cameras.json")
        let initial = try Self.rows(baseline)
        try #require(
            !initial.contains {
                $0["id"] as? Int == camera.id || $0["stable_id"] as? String == camera.stableID
                    || $0["path"] as? String == camera.path
            }
        )

        func view(_ step: String) async throws -> [[Int]] {
            try await cli.sh("\(helper) \(step)") { result in
                try result.requireSuccess()
                return try JSONDecoder().decode([[Int]].self, from: Data(result.stdout.utf8))
            }
        }

        let first = try await view("view-camera")
        let listing = try await inventory()
        let rows = try Self.rows(listing)
        let matches = rows.filter { $0["topic"] as? String == topic }
        try #require(matches.count == 1)
        let selected = try #require(matches.first)
        let stable =
            selected["stable_id"] as? String == camera.stableID
            && selected["id"] as? Int == camera.id && selected["path"] as? String == camera.path
            && selected["online"] as? Bool == camera.online
            && selected["transport"] as? Int == camera.transport
        try #require(stable)
        let others = rows.filter { $0["topic"] as? String != topic }
        try #require(try Self.encode(others) == baseline)
        try save(listing, "cameras-after-cancel.json")

        let later = try await view("reopen-camera")
        let seen = first + later
        try #require(seen.map(\.count) == [2, 2, 2] && seen.map(\.first) == [0, 1, 2])
        try #require(seen[0][1] < seen[1][1] && seen[1][1] < seen[2][1])
        try save(JSONEncoder().encode(seen), "viewed.json")
        try await cli.sh("\(helper) before-remove")
    }

    func requireDeparture(helper: String) async throws {
        let baseline = try read("initial-cameras.json")
        let clock = ContinuousClock()
        let deadline = clock.now + .seconds(45)
        while clock.now < deadline {
            let remaining = clock.now.duration(to: deadline).components
            let timeout = min(
                15,
                max(1, Int(remaining.seconds) + (remaining.attoseconds > 0 ? 1 : 0))
            )
            if try await inventory(timeout: timeout) == baseline {
                try await cli.sh("\(helper) departed")
                let settled = try await inventory()
                try #require(settled == baseline)
                try save(settled, "cameras-after-remove.json")
                return
            }
            try await Task.sleep(for: .milliseconds(400))
        }
        throw CocoaError(
            .fileReadUnknown,
            userInfo: [NSLocalizedDescriptionKey: "Removed publisher remained in the camera list"]
        )
    }
}
