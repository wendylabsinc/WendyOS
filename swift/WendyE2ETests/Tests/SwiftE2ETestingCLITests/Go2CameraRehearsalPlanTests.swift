import Foundation
import Testing

@testable import SwiftE2ETestingCLI

@Suite
struct Go2CameraRehearsalPlanTests {
    @Test
    func `generates a sealed physical procedure without marking cases run`() throws {
        let fixture = try Fixture()
        defer { fixture.remove() }

        let plan = try Go2CameraRehearsalPlan.generate(
            inventory: fixture.inventory,
            output: fixture.output,
            repository: Self.repositoryRoot
        )

        #expect(plan["output"] as? String == fixture.output.resolvingSymlinksInPath().path)
        #expect((plan["target"] as? [String: Any])?["node"] as? String == "/dev/video128")
        #expect((plan["cases"] as? [String: String])?.values.allSatisfy { $0 == "not_run" } == true)
        #expect((plan["source_sha256"] as? [String: String])?.count == 8)
        #expect(
            (plan["source_sha256"] as? [String: String])?.keys.contains(
                "swift/WendyE2ETests/Sources/SwiftE2ETestingCLI/Go2CameraRehearsalPlan.swift"
            ) == true
        )

        let capture = try String(
            contentsOf: fixture.output.appendingPathComponent("capture-cli.sh"),
            encoding: .utf8
        )
        #expect(!capture.contains("--json"))
        #expect(capture.contains("2> physical.stderr"))
        #expect(capture.contains("--stable-id 'ros2:observed front'"))
        #expect(capture.contains("'reserved companion:50052'"))

        let commands = try Self.jsonObject(
            at: fixture.output.appendingPathComponent("commands.json")
        )
        let remove = try #require(commands["remove_owned_consumer"] as? [String])
        #expect(remove.last == "--force")
        #expect(!String(describing: commands).contains("--cleanup"))
        #expect(!String(describing: commands).contains("--delete-volumes"))

        let consumer = fixture.output.appendingPathComponent("consumer", isDirectory: true)
        let manifest = try Self.jsonObject(at: consumer.appendingPathComponent("wendy.json"))
        #expect(manifest["entitlements"] as? [[String: String]] == [["type": "camera"]])
        let environment = try #require(manifest["env"] as? [String: String])
        #expect(environment["GO2_CAMERA_NODE"] == "/dev/video128")
        #expect(environment["GO2_CAMERA_NONCE"] == plan["nonce"] as? String)

        let guide = try String(
            contentsOf: fixture.output.appendingPathComponent("procedure.txt"),
            encoding: .utf8
        )
        #expect(guide.contains("Recorded service replay remains pending"))
        let readOnly = try #require(
            guide.components(separatedBy: "\nExact read-only commands:\n").last?
                .components(separatedBy: "\nExact commands that change the target").first
        )
        #expect(
            readOnly.split(separator: "\n").compactMap { $0.split(separator: ": ").first }
                == ["device_info", "cameras", "apps_before_and_after", "owned_consumer_logs"]
        )
        for word in [" run ", " remove ", "--force", "--yes", "--detach"] {
            #expect(!readOnly.contains(word))
        }
        let changing = try #require(
            guide.components(separatedBy: "\nExact commands that change the target").last
        )
        #expect(changing.contains("deploy_owned_consumer:"))
        #expect(changing.contains("remove_owned_consumer:"))

        let attributes = try FileManager.default.attributesOfItem(atPath: fixture.output.path)
        #expect(try #require(attributes[.posixPermissions] as? NSNumber).intValue & 0o777 == 0o700)
    }

    @Test(arguments: ["wrong-camera", "ambiguous-camera", "image"])
    func `refuses wrong or ambiguous camera identity and floating image`(failure: String) throws {
        let fixture = try Fixture()
        defer { fixture.remove() }
        var object = try Self.jsonObject(at: fixture.inventory)
        var target = try #require(object["target"] as? [String: Any])
        switch failure {
        case "wrong-camera":
            target["camera_stable_id"] = "ros2:other"
            object["target"] = target
        case "ambiguous-camera":
            let rows = [
                ["id": 128, "stable_id": "ros2:observed front"],
                ["id": 129, "stable_id": "ros2:observed front"],
            ]
            let path = fixture.recordsDirectory.appendingPathComponent("camera_list")
            try JSONSerialization.data(withJSONObject: rows).write(to: path)
        case "image":
            object["consumer_image"] = "latest"
        default:
            Issue.record("Unhandled plan refusal: \(failure)")
            return
        }
        try Self.writeJSON(object, to: fixture.inventory)

        #expect(throws: (any Error).self) {
            try Go2CameraRehearsalPlan.generate(
                inventory: fixture.inventory,
                output: fixture.output,
                repository: Self.repositoryRoot
            )
        }
        #expect(!FileManager.default.fileExists(atPath: fixture.output.path))
    }

    private static let repositoryRoot = URL(fileURLWithPath: #filePath)
        .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        .deletingLastPathComponent().deletingLastPathComponent()

    private static func jsonObject(at url: URL) throws -> [String: Any] {
        try #require(
            JSONSerialization.jsonObject(with: Data(contentsOf: url)) as? [String: Any]
        )
    }

    private static func writeJSON(_ value: Any, to url: URL) throws {
        try JSONSerialization.data(withJSONObject: value, options: [.sortedKeys]).write(to: url)
    }

    private struct Fixture {
        let root = FileManager.default.temporaryDirectory
            .appendingPathComponent("go2-camera-plan \(UUID().uuidString)", isDirectory: true)
        var inventory: URL { root.appendingPathComponent("inventory.json") }
        var output: URL { root.appendingPathComponent("plan output", isDirectory: true) }
        var recordsDirectory: URL { root.appendingPathComponent("records", isDirectory: true) }

        init() throws {
            try FileManager.default.createDirectory(
                at: recordsDirectory,
                withIntermediateDirectories: true
            )
            let cli = root.appendingPathComponent("candidate CLI")
            let agent = root.appendingPathComponent("candidate-agent")
            try Data("inert fixture CLI".utf8).write(to: cli)
            try Data("inert fixture Agent".utf8).write(to: agent)
            try FileManager.default.setAttributes(
                [.posixPermissions: 0o700],
                ofItemAtPath: cli.path
            )
            let cameraList = Data(
                #"[{"id":128,"stable_id":"ros2:observed front"}]"#.utf8
            )
            var records: [String: String] = [:]
            for name in Go2CameraRehearsalPlan.recordNames {
                let path = recordsDirectory.appendingPathComponent(name)
                try (name == "camera_list" ? cameraList : Data("saved \(name)".utf8)).write(
                    to: path
                )
                records[name] = path.path
            }
            let firmware = root.appendingPathComponent("firmware record")
            try Data("recorded firmware identity".utf8).write(to: firmware)
            let object: [String: Any] = [
                "cli_binary": cli.path,
                "agent_binary": agent.path,
                "source_commit": String(repeating: "a", count: 40),
                "consumer_image": "example.invalid/reviewed-media@sha256:"
                    + String(repeating: "b", count: 64),
                "target": [
                    "selector": "reserved companion:50052", "serial": "COMPANION-ONLY",
                    "owner": "operator", "board": "Orin", "kernel": "pinned",
                    "camera_stable_id": "ros2:observed front",
                ],
                "robot": [
                    "serial": "ROBOT-ONLY", "model": "Unitree Go2", "firmware": "pinned firmware",
                    "firmware_record": firmware.path, "wired_interface": "eth0",
                    "topic": "/frontvideostream", "resolution": 360,
                ],
                "records": records,
            ]
            try JSONSerialization.data(withJSONObject: object, options: [.sortedKeys]).write(
                to: inventory
            )
        }

        func remove() {
            try? FileManager.default.removeItem(at: root)
        }
    }
}
