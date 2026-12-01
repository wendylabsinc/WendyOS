import Foundation
import Testing
import WendyE2ETesting

@Suite
struct `'wendy device apps start'` {
    let scenario = CLIAndAgentScenario()

    /**
     Starting a stopped prebuilt HTTP service with --detach confirms the app
     and its saved restart policy. Its endpoint responds from a different
     process instance while retaining the same app identity and payload version.
     Resource snapshots show the same app running, stopped, and running again.
     */
    @Test(.enabled(if: directHTTPAppTestsEnabled))
    func `restarts a prebuilt HTTP app as a new responding process`() async throws {
        try await HTTPAppFixture.runDirect { cli, _ in
            try await HTTPAppFixture.withComposeApp(cli: cli) { app in
                let original = try await app.response(cli)
                try await requireSnapshot(cli, app: app, state: "running")
                try await app.stop(cli, expectedVersion: nil)
                try await requireSnapshot(cli, app: app, state: "stopped")
                try await app.start(cli)
                let restarted = try await app.response(cli)
                #expect(restarted.instance != original.instance)
                try await requireSnapshot(cli, app: app, state: "running")
                try await app.requireState(cli, "RUNNING", expectedVersion: nil)
            }
        }
    }

    private func requireSnapshot(
        _ cli: WendyE2ESession,
        app: HTTPAppFixture,
        state: String
    ) async throws {
        struct Snapshot: Decodable {
            struct Container: Decodable {
                let name: String
                let state: String
            }
            let containers: [Container]
        }
        try await cli.sh("\(app.command) device top") { result in
            try result.requireSuccess()
            let snapshot = try JSONDecoder().decode(Snapshot.self, from: Data(result.stdout.utf8))
            let rows = snapshot.containers.filter { $0.name == app.app }
            #expect(rows.map(\.state) == [state])
        }
    }

    /**
     An explicitly named application that is absent from the device fails
     without inventing success or changing the inventory of deployed apps.
     The diagnostic identifies the requested app so the caller can correct it.
     */
    @Test(.enabled(if: directHTTPAppTestsEnabled))
    func `rejects a missing application and preserves deployed app state`() async throws {
        try await HTTPAppFixture.runDirect { cli, _ in
            try await HTTPAppFixture.withProject(cli: cli, imageMayBeImported: false) { app in
                try await cli.sh("\(app.command) device apps start \(app.app) --detach") { result in
                    #expect(result.status.isFailure)
                    #expect(result.stderr.contains(app.app))
                    #expect(result.stdout.isEmpty)
                }
                let after = try await app.inventory(cli)
                #expect(!after.contains { $0.name == app.app })
            }
        }
    }

    /**
     Starting a stopped HTTP app with `--detach` acknowledges the named app,
     saves the `unless-stopped` restart policy, and runs the deployed version.
     Its HTTP response identifies a new process instance of the same app.
     */
    @Test(
        .enabled(if: httpAppTestsEnabled),
        .disabled(
            "Fixture blocked: Jetson build host has no BuildKit and the CLI host has no container builder; validate a supported builder path before enabling"
        )
    )
    func `restarts the stopped HTTP app with a new responding process`() async throws {
        try await HTTPAppFixture.scenario().run { cli, _ in
            try await HTTPAppFixture.withApp(cli: cli) { app in
                let original = try await app.response(cli)
                try await app.stop(cli)
                try await app.start(cli)
                let restarted = try await app.response(cli)
                #expect(restarted.instance != original.instance)
                try await app.requireState(cli, "RUNNING")
            }
        }
    }

    /**
     Displays usage for `wendy device apps start`. The output includes the
     command synopsis, local flags, inherited global flags, and concise
     descriptions. Help exits successfully, writes to stdout, emits no
     stderr, and leaves configuration, cache, project, cloud, and device
     state untouched.
     */
    @Test
    func `prints command help`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await cli.sh("wendy device apps start --help") { result in
                #expect(result.status.isSuccess)
                #expect(result.stdout.contains("Start an application"))
                #expect(result.stdout.contains("wendy device apps start [app-name] [flags]"))
                #expect(result.stdout.contains("--detach"))
                #expect(result.stdout.contains("--device"))
                #expect(result.stdout.contains("--json"))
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
            "WDY-1952: explicit-target startup needs seeded managed-agent application state without a physical device."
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
            try await cli.sh("wendy device apps start example --detach --json") { result in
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
     A newly deployed, stopped service prints its app identity on stdout and
     stderr, then exits 23. An attached JSON start succeeds and puts both lines
     on stderr. Its single result names the app and reports the crash and exit
     code observed in containerd and the fresh app listing. A separate HTTP
     app keeps serving from the same process.
     */
    @Test(.enabled(if: managedHTTPAppTestsEnabled))
    func `starts an application and streams output`() async throws {
        try #require(WendyE2EMachine.cli.os == .linux && !WendyE2EEnvironment.parallel)
        try await HTTPAppFixture.runDirect { cli, _ in
            try await cli.sh("command -v ctr >/dev/null")
            try await HTTPAppFixture.withComposeApp(cli: cli, allowKeylessInventoryWarning: true) {
                peer in
                let before = try await peer.response(cli)
                try await HTTPAppFixture.withProject(
                    cli: cli,
                    imageMayBeImported: false,
                    mode: .prebuiltCompose,
                    allowKeylessInventoryWarning: true
                ) { app in
                    let script = HTTPAppFixture.supportDirectory.appendingPathComponent(
                        "finite_start.py"
                    ).path
                    try await cli.sh(
                        "python3 -I \(HTTPAppFixture.quote(script)) \(app.app) \(app.command)"
                    ) { result in
                        try result.requireSuccess()
                        let observation = try JSONDecoder().decode(
                            StartObservation.self,
                            from: Data(result.stdout.utf8)
                        )
                        try observation.check(app)
                    }
                }
                let after = try await peer.response(cli, retryStartup: false)
                #expect(after.instance == before.instance)
                #expect(after.requests > before.requests)
            }
        }
    }

    private struct StartObservation: Decodable {
        struct Result: Decodable {
            let app, action, status, terminationReason: String
            let exitCode: Int
            let detached: Bool?
        }
        struct App: Decodable {
            let name, runningState, terminationReason: String
            let exitCode: Int
        }
        let cliExit, taskExit, pid: Int
        let stdout, stderr: String
        let inventory: App

        func check(_ fixture: HTTPAppFixture) throws {
            let app = fixture.app
            try #require(cliExit == 0)
            try #require(taskExit == 23 && pid > 1)
            let result = try JSONDecoder().decode(Result.self, from: Data(stdout.utf8))
            #expect(result.app == app && result.action == "start" && result.status == "stopped")
            #expect(
                result.detached != true && result.exitCode == taskExit
                    && result.terminationReason == "crashed"
            )
            #expect(inventory.name == app && inventory.runningState == "STOPPED")
            #expect(
                inventory.exitCode == taskExit
                    && inventory.terminationReason == result.terminationReason
            )

            var lines = stderr.components(separatedBy: "\n")
            for marker in ["stdout " + app, "stderr " + app] {
                let index = try #require(lines.firstIndex(of: marker))
                lines.remove(at: index)
            }
            #expect(fixture.inventoryDiagnosticIsAllowed(lines.joined(separator: "\n")))
        }
    }

    /**
     `--detach` starts the app and returns after start-up status is known
     without streaming logs.
     */
    @Test(
        .disabled(
            "WDY-1952: detached startup needs seeded managed-agent application/container state."
        )
    )
    func `starts detached when requested`() async throws {}

    /**
     A missing app name or unknown deployed app produces a usage or not-found
     diagnostic and no new container is created.
     */
    @Test(
        .disabled(
            "WDY-1952: unknown-application behavior needs seeded managed-agent application/container state."
        )
    )
    func `reports unknown applications without creating containers`() async throws {}

    /**
     Rejects flags that are not part of the command's documented interface.

     The command reports a usage error on stderr and does not perform the
     requested operation.
     */
    @Test
    func `rejects undocumented flags`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await cli.sh("wendy device apps start example --bogus") { result in
                #expect(result.status.isFailure)
                #expect(result.stdout == "")
                #expect(result.stderr.contains("unknown flag"))
            }
        }
    }

    /**
     Rejects more positional arguments than the command's documented interface
     accepts.

     Validation fails before the requested cloud or device operation begins.
     */
    @Test
    func `rejects extra positional arguments`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await cli.sh("wendy device apps start one two") { result in
                #expect(result.status.isFailure)
                #expect(result.stdout == "")
                #expect(result.stderr.contains("accepts at most 1 arg(s), received 2"))
            }
        }
    }
}
