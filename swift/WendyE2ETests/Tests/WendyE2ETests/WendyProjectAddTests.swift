import Foundation
import Testing
import WendyE2ETesting

@Suite
struct `'wendy project add'` {
    let scenario = CLIAndAgentScenario()

    /**
     Explicit capability fields are validated and preserved in the saved
     manifest. A dry run previews the same changes without writing. Existing
     capabilities, service settings, readiness, hooks, and unknown fields survive.
     */
    @Test
    func `previews and adds a capability with its configuration`() async throws {
        try await scenario.run(authenticated: false) { cli, _ in
            for type in ["gpio", "i2c", "persist", "http"] {
                try await FirstAppFixture.prepareProject(cli)
                let flags: [String]
                let entry: [String: Any]
                switch type {
                case "gpio":
                    flags = ["--pins", "4,17"]
                    entry = ["type": type, "pins": [4, 17]]
                case "i2c":
                    flags = ["--bus", "i2c-1"]
                    entry = ["type": type, "device": "i2c-1"]
                case "persist":
                    flags = ["--name", "recordings", "--path", "/data/recordings"]
                    entry = ["type": type, "name": "recordings", "path": "/data/recordings"]
                default:
                    flags = ["--port", "3001"]
                    entry = ["type": type, "port": 3001]
                }
                let before = try await FirstAppFixture.snapshot(cli)
                let command = ["project", "add", type, "--json"] + flags
                let preview = try await FirstAppFixture.run(cli, command + ["--dry-run"])
                let planned = try FirstAppFixture.editSummary(preview, saved: false, dryRun: true)
                let expectedChanges: [[String: Any]] = entry.sorted { $0.key < $1.key }.map {
                    ["path": "/entitlements/1/\($0.key)", "before": NSNull(), "after": $0.value]
                }
                #expect(planned as NSArray == expectedChanges as NSArray)
                #expect(try await FirstAppFixture.snapshot(cli) == before)
                let saved = try await FirstAppFixture.run(cli, command)
                let changes = try FirstAppFixture.editSummary(saved, saved: true, dryRun: false)
                #expect(changes as NSArray == expectedChanges as NSArray)
                var expected = try FirstAppFixture.object(FirstAppFixture.project)
                expected["entitlements"] = [
                    ["type": "network", "mode": "host"] as [String: Any], entry,
                ]
                try await FirstAppFixture.sameManifest(cli, expected)
                try await FirstAppFixture.validate(cli)
            }
        }
    }

    /**
     Invalid capability data, irrelevant flags, and missing required values
     fail with a diagnostic before saving. A failed add leaves every project
     file and permission unchanged.
     */
    @Test
    func `rejects incomplete or invalid capability data before saving`() async throws {
        try await scenario.run(authenticated: false) { cli, _ in
            for (options, diagnostic) in [
                (["persist", "--name", "recordings"], "requires --path"),
                (
                    ["persist", "--name", "recordings", "--path", "relative"],
                    "persist path must be absolute"
                ),
                (["http", "--port", "0"], "port must be between"),
                (["http", "--port", "65536"], "port must be between"),
                (["http", "--port", "three"], "must be an integer"),
                (["i2c", "--bus", "not-a-bus"], "i2c-N format"),
                (["gpio", "--pins", "one"], "invalid pin"),
                (["gpio", "--port", "3001"], "does not use --port"),
                (["unknown"], "unknown capability"),
            ] {
                try await FirstAppFixture.prepareProject(cli)
                let before = try await FirstAppFixture.snapshot(cli)
                let result = try await FirstAppFixture.run(
                    cli,
                    ["project", "add"] + options + ["--json"],
                    succeeds: false
                )
                #expect(result.stdout == "")
                #expect(try FirstAppFixture.object(result.stderr)["error"] != nil)
                #expect(result.readableStderr.contains(diagnostic))
                #expect(try await FirstAppFixture.snapshot(cli) == before)
            }
        }
    }

    /**
     `--service` adds a local capability override only to that service. App
     defaults and the other fields of the service are preserved.
     */
    @Test
    func `adds a capability only to the selected service`() async throws {
        try await scenario.run(authenticated: false) { cli, _ in
            try await FirstAppFixture.prepareProject(cli)
            let result = try await FirstAppFixture.run(
                cli,
                ["project", "add", "http", "--port", "3002", "--service", "worker", "--json"]
            )
            let changes = try FirstAppFixture.editSummary(result, saved: true, dryRun: false)
            let expectedChanges: [[String: Any]] = [
                [
                    "path": "/services/worker/entitlements/1/port", "before": NSNull(),
                    "after": 3002,
                ],
                [
                    "path": "/services/worker/entitlements/1/type", "before": NSNull(),
                    "after": "http",
                ],
            ]
            #expect(changes as NSArray == expectedChanges as NSArray)
            var expected = try FirstAppFixture.object(FirstAppFixture.project)
            var services = try #require(expected["services"] as? [String: Any])
            var worker = try #require(services["worker"] as? [String: Any])
            worker["entitlements"] = [["type": "audio"], ["type": "http", "port": 3002]]
            services["worker"] = worker
            expected["services"] = services
            try await FirstAppFixture.sameManifest(cli, expected)
        }
    }

    /**
     `camera --format` and `--stamp` state what the app's camera node carries
     and what each frame's timestamp holds. Both keys are saved on the new
     camera entry, and the saved manifest validates.
     */
    @Test
    func `'camera --format' and '--stamp' write the camera node settings`() async throws {
        try await scenario.run(authenticated: false) { cli, _ in
            try await FirstAppFixture.prepareProject(cli)
            let result = try await FirstAppFixture.run(
                cli,
                ["project", "add", "camera", "--format", "native", "--stamp", "frame", "--json"]
            )
            let entry = ["type": "camera", "format": "native", "stamp": "frame"]
            try await Self.expectCameraEntry(cli, result, entry)
        }
    }

    /**
     `camera --size` states the size the app asks of the camera, and `--preset`
     the encoder preset of an `h264` node. Both keys are saved next to the
     format, and the saved manifest validates.
     */
    @Test
    func `'camera --size' and '--preset' write the size and encoder preset`() async throws {
        try await scenario.run(authenticated: false) { cli, _ in
            try await FirstAppFixture.prepareProject(cli)
            let result = try await FirstAppFixture.run(
                cli,
                [
                    "project", "add", "camera", "--format", "h264", "--preset", "veryfast",
                    "--size", "1280x720", "--json",
                ]
            )
            let entry = [
                "type": "camera", "format": "h264", "preset": "veryfast", "size": "1280x720",
            ]
            try await Self.expectCameraEntry(cli, result, entry)
        }
    }

    /**
     Invalid camera node settings fail with a diagnostic that names the key and
     the accepted values. A preset is refused unless the entry states format
     `h264`. A failed add leaves every project file unchanged.
     */
    @Test
    func `rejects invalid camera node settings before saving`() async throws {
        try await scenario.run(authenticated: false) { cli, _ in
            for (options, diagnostic) in [
                (["--format", "mjpeg"], "camera format must be one of"),
                (["--stamp", "clock"], "camera stamp must be one of"),
                (["--size", "15x15"], "even width and height of at least 16 pixels"),
                (["--size", "1920"], "camera size must be WxH in pixels"),
                (["--format", "h264", "--preset", "slow"], "camera preset must be one of"),
                (["--format", "native", "--preset", "veryfast"], "preset applies only to format"),
            ] {
                try await FirstAppFixture.prepareProject(cli)
                let before = try await FirstAppFixture.snapshot(cli)
                let result = try await FirstAppFixture.run(
                    cli,
                    ["project", "add", "camera"] + options + ["--json"],
                    succeeds: false
                )
                #expect(result.stdout == "")
                #expect(try FirstAppFixture.object(result.stderr)["error"] != nil)
                #expect(result.readableStderr.contains(diagnostic))
                #expect(try await FirstAppFixture.snapshot(cli) == before)
            }
        }
    }

    private static func expectCameraEntry(
        _ cli: WendyE2ESession,
        _ result: WendyE2EShellResult,
        _ entry: [String: String]
    ) async throws {
        let changes = try FirstAppFixture.editSummary(result, saved: true, dryRun: false)
        let expectedChanges: [[String: Any]] = entry.sorted { $0.key < $1.key }.map {
            ["path": "/entitlements/1/\($0.key)", "before": NSNull(), "after": $0.value]
        }
        #expect(changes as NSArray == expectedChanges as NSArray)
        var expected = try FirstAppFixture.object(FirstAppFixture.project)
        expected["entitlements"] = [["type": "network", "mode": "host"], entry]
        try await FirstAppFixture.sameManifest(cli, expected)
        try await FirstAppFixture.validate(cli)
    }
}
