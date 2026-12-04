import Foundation
import Testing
import WendyE2ETesting

@Suite
struct `'wendy device camera view'` {
    let scenario = CLIAndAgentScenario()

    /**
     Displays usage for `wendy device camera view`. The output includes the
     command synopsis, local flags, inherited global flags, and concise
     descriptions. Help exits successfully, writes to stdout, emits no
     stderr, and leaves configuration, cache, project, cloud, and device
     state untouched.
     */
    @Test
    func `prints command help`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await cli.sh("wendy device camera view --help") { result in
                #expect(result.status.isSuccess)
                #expect(result.stdout.contains("Stream video from a device camera"))
                #expect(result.stdout.contains("wendy device camera view [flags]"))
                #expect(result.stdout.contains("--id"))
                #expect(result.stdout.contains("--width"))
                #expect(result.stdout.contains("--height"))
                #expect(result.stdout.contains("--fps"))
                #expect(result.stdout.contains("--stdout"))
                #expect(result.stdout.contains("--device"))
                #expect(result.stderr == "")
            }
        }
    }

    /**
     `--device` selects the target device hostname and skips discovery and
     pickers.
     */
    @Test(
        .disabled(
            "WDY-1952: explicit-target viewing needs a seeded managed agent and simulated camera capability without physical hardware."
        )
    )
    func `uses explicit device selection without prompting`() async throws {}

    /**
     Without an explicit or configured device in a non-interactive context,
     reports that a device selection is required, emits no prompt escape
     sequences, and performs no device operation.
     */
    @Test
    func `reports missing device selection in non-interactive mode`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await cli.sh("wendy device camera view --stdout --json") { result in
                #expect(result.status.isFailure)
                #expect(result.stdout == "")
                #expect(result.stderr.contains("no device specified"))
                #expect(!result.stderr.contains("Select a device"))
            }
        }
    }

    /**
     Connection failures, timeouts, and incompatible agent responses produce
     stderr diagnostics and a failure status. Output does not claim that the
     operation succeeded.
     */
    @Test(
        .disabled(
            "WDY-1952: connection and incompatible-RPC failures need controllable seeded managed-agent responses."
        )
    )
    func `reports unreachable devices without partial success`() async throws {}

    /**
     Streams video from the selected camera using the requested dimensions and
     frame rate. Interactive mode opens a viewer when available.
     */
    @Test(
        .disabled(
            "WDY-1952: camera playback needs seeded encoded frames plus controlled local viewer dependencies."
        )
    )
    func `streams camera video`() async throws {}

    /**
     A ROS Image publisher appears in the device camera list. Selecting its numeric
     ID streams changing pixels. After cancellation the same camera can be reopened
     by stable ID to see a later exposure. Removing the publisher restores the
     camera list while the independent ROS peer continues exchanging heartbeats.
     */
    @Test(
        .enabled(
            if: ProcessInfo.processInfo.environment["WENDY_E2E_ROS2_PERCEPTION"] == "true"
                && ProcessInfo.processInfo.environment["WENDY_E2E_ROS2_DEVICE_BUS"] == "true"
        )
    )
    func `reopens a live ROS camera and observes its removal`() async throws {
        let fixture = ROS2Fixture(deviceBus: true)
        let app = fixture.app
        let helper = "python3 -BI \"$WENDY_E2E_CLI_REPO_DIR/swift/Scripts/ROS2Perception/journey.py\" " + app
        let camera = CLIAndAgentScenario(
            before: { cli, agent in
                try await fixture.prepare(cli, agent: agent)
                try await cli.sh("\(helper) configure-camera")
                try await ROS2CameraObserver(cli, app: app).recordBaseline()
            },
            after: { cli, _ in
                var errors: [String] = []
                do { try await fixture.cleanUp(cli) } catch { errors.append("\(error)") }
                do { try await cli.sh("\(helper) restore") } catch { errors.append("\(error)") }
                do {
                    let directory = try #require(cli.recorder?.testDirectoryPath)
                    let export = LocalCLIAssertions.quote(directory + "/perception")
                    try await cli.sh(
                        "if test -d \(app)/perception; then test ! -e \(export) && cp -R \(app)/perception \(export); fi"
                    )
                } catch { errors.append("\(error)") }
                try #require(errors.isEmpty, "\(errors)")
            }
        )
        try await camera.run(authenticated: false) { cli, _ in
            try await fixture.deployApp(cli)
            try await cli.sh("\(helper) start-peer")
            let observer = try ROS2CameraObserver(cli, app: app)
            try await observer.watch(helper: helper)
            try await fixture.remove(cli)
            try await observer.requireDeparture(helper: helper)
        }
    }

    /**
     An encoded viewer of the selected camera receives the known input while a raw
     reader joins, cancels and rejoins. Cancelling the last reader releases the device.
     */
    @Test(.enabled(if: ProcessInfo.processInfo.environment["WENDY_E2E_V4L2_OWNER"] != nil))
    func `writes encoded video to stdout when requested`() async throws {
        let idle: CLIAndAgentScenario.Hook = { cli, agent in
            try #require(cli.machine.isLocal && agent.machine.isLocal && cli.machine.os == .linux)
            try #require(WendyE2EEnvironment.isolation == .perTest && !WendyE2EEnvironment.parallel)
            try await cli.sh(#"python3 -BI "$WENDY_E2E_CLI_REPO_DIR/swift/WendyE2ETests/Support/v4l2/observe-capture.py" idle"#)
        }
        struct Receipt: Decodable {
            let agent: Int
            let phases: [String: Phase]
            struct Phase: Decodable {
                let decoded: [String: [Double]]
                let raw: [String: String]?
            }
        }
        let capture = CLIAndAgentScenario(before: idle, after: idle)
        try await capture.run(authenticated: false) { cli, _ in
            try await cli.sh(#"python3 -BI "$WENDY_E2E_CLI_REPO_DIR/swift/WendyE2ETests/Support/v4l2/observe-capture.py" capture"#) { result in
                try result.requireSuccess()
                let receipt = try JSONDecoder().decode(Receipt.self, from: Data(result.stdout.utf8))
                try #require(receipt.agent > 0)
                try #require(Set(receipt.phases.keys) == ["0", "1", "2", "3"])
                for (index, phase) in receipt.phases {
                    try #require(Set(phase.decoded.keys) == ["0", "1"])
                    #expect(phase.decoded.values.allSatisfy { $0.count == 4 })
                    if index == "1" || index == "3" {
                        let raw = try #require(phase.raw)
                        #expect(Set(raw.keys) == ["0", "1"] && Set(raw.values).count == 2)
                    } else {
                        #expect(phase.raw == nil)
                    }
                }
            }
        }
    }

    /**
     An unpaired ONVIF camera appears in discovery and is hidden from the default list.
     After storing its login, the same camera appears in the default list. Its credentials
     pass the RTSP challenge, and selecting its MAC-based stable ID streams the changing
     images from its advertised profile.
     */
    @Test(.enabled(if: ProcessInfo.processInfo.environment["WENDY_E2E_IP_CAMERA"] == "true"))
    func `streams advancing frames from a paired network camera by stable ID`() async throws {
        try #require(
            WendyE2EMachineOS.current == .linux && WendyE2EEnvironment.cliAddress == nil
                && WendyE2EEnvironment.agentAddress == nil
        )
        try #require(WendyE2EEnvironment.isolation == .perTest && !WendyE2EEnvironment.parallel)
        let helper =
            #"python3 -BI "$WENDY_E2E_CLI_REPO_DIR/swift/WendyE2ETests/Support/ip_camera.py""#
        let wendy = #"exec "$WENDY_E2E_CLI_BIN_DIR/wendy" --device "$WENDY_E2E_DEVICE_ADDRESS""#
        let camera = CLIAndAgentScenario(
            before: { cli, _ in try await cli.sh("\(helper) prepare") },
            after: { cli, _ in
                try await cli.sh("if test -f ip-camera-login-id; then \(helper) cleanup; fi")
            }
        )
        struct Camera: Decodable {
            let id: Int
            let stable_id: String?
            let address: String?
            let mac: String?
            let transport: Int?
            let online: Bool?
            let has_credentials: Bool?
        }
        struct Capture: Decodable {
            let viewerPID: Int
            let frames: Int
            let phases: [Int]
        }
        let mac = "02:70:40:00:00:02"
        let stableID = "ip-mac:" + mac
        try await camera.run(authenticated: false) { cli, _ in
            func list(_ options: String = "") async throws -> [Camera] {
                try await cli.sh("\(wendy) --json device camera list \(options)") { result in
                    try result.requireSuccess()
                    return try JSONDecoder().decode([Camera].self, from: Data(result.stdout.utf8))
                }
            }
            let discovered = try await list("--all --refresh").filter { $0.stable_id == stableID }
            try #require(discovered.count == 1)
            let owned = discovered[0]
            try #require(
                (200...255).contains(owned.id) && owned.mac == mac && owned.address == "192.0.2.2"
            )
            try #require(
                owned.transport == 3 && owned.online == true && owned.has_credentials != true
            )
            let unpaired = try await list()
            try #require(!unpaired.contains { $0.stable_id == stableID })

            try await cli.sh("exec \(helper) login \(owned.id)")
            let visible = try await list().filter { $0.stable_id == stableID }
            try #require(
                visible.count == 1 && visible[0].id == owned.id
                    && visible[0].mac == mac && visible[0].address == owned.address
                    && visible[0].online == true && visible[0].transport == 3
                    && visible[0].has_credentials == true
            )
            try await cli.sh("\(wendy) device camera test \(owned.id)") { result in
                try result.requireSuccess()
                let expected =
                    "Camera \(owned.id): credentials accepted (192.0.2.2): camera \(owned.id) at 192.0.2.2 accepted the credentials."
                try #require(
                    result.stdout.trimmingCharacters(in: .whitespacesAndNewlines) == expected
                )
            }
            try await cli.sh("\(helper) view \(stableID)") { result in
                try result.requireSuccess()
                let view = try JSONDecoder().decode(Capture.self, from: Data(result.stdout.utf8))
                try #require(
                    view.viewerPID > 1 && view.frames >= view.phases.count && view.phases.count >= 3
                )
                for (previous, next) in zip(view.phases, view.phases.dropFirst()) {
                    #expect(next == (previous + 1) % 4)
                }
            }
        }
    }

    /**
     Invalid camera ids, dimensions, or frame rates fail before a remote camera
     stream is opened.
     */
    @Test(
        .disabled(
            "WDY-1958: semantic camera dimensions and frame rates are not validated locally before target connection/RPC."
        )
    )
    func `validates camera parameters before streaming`() async throws {}

    /**
     Cancelling the viewer closes the remote stream and local viewer process
     without changing camera settings.
     */
    @Test(
        .disabled(
            "WDY-1952: viewer cancellation cleanup needs seeded streaming RPC state and harness process control."
        )
    )
    func `shuts down cleanly on cancellation`() async throws {}

    /**
     Rejects flags that are not part of the command's documented interface.

     The command reports a usage error on stderr and does not perform the
     requested operation.
     */
    @Test
    func `rejects undocumented flags`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await cli.sh("wendy device camera view --bogus") { result in
                #expect(result.status.isFailure)
                #expect(result.stdout == "")
                #expect(result.stderr.contains("unknown flag"))
            }
        }
    }

    /**
     Rejects positional arguments because this command is entirely flag-driven.

     The command reports a usage error instead of treating undocumented input as
     a valid request.
     */
    @Test(
        .disabled(
            "WDY-1934: 'wendy device camera view' silently accepts positional arguments because the leaf command has no cobra.NoArgs validator."
        )
    )
    func `rejects undocumented positional arguments`() async throws {}
}
