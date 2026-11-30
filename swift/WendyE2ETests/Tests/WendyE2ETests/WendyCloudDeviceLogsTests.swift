import Foundation
import Testing
import WendyE2ETesting

@Suite
struct `'wendy cloud device logs'` {
    let scenario = CLIAndAgentScenario()

    /**
     Displays usage for `wendy cloud device logs`. The output includes the
     command synopsis, local flags, inherited global flags, and concise
     descriptions. Help exits successfully, writes to stdout, emits no
     stderr, and leaves configuration, cache, project, cloud, and device
     state untouched.
     */
    @Test
    func `prints command help`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await cli.sh("wendy cloud device logs --help") { result in
                #expect(result.status.isSuccess)
                #expect(
                    result.stdout.contains(
                        "Stream logs from containers on WendyOS or the firmware console on Wendy Lite"
                    )
                )
                #expect(result.stdout.contains("wendy cloud device logs [app] [flags]"))
                #expect(result.stdout.contains("--app"))
                #expect(result.stdout.contains("--service"))
                #expect(result.stdout.contains("--level"))
                #expect(result.stdout.contains("--tail"))
                #expect(result.stdout.contains("--device"))
                #expect(result.stderr == "")
            }
        }
    }

    /**
     `--device` selects the cloud device and skips local discovery and pickers.
     */
    @Test(
        .disabled(
            "WDY-1949/WDY-1952: explicit cloud-target log streaming needs a seeded managed agent with telemetry state."
        )
    )
    func `uses explicit device selection without prompting`() async throws {}

    /**
     Without an explicit or configured device in a non-interactive context,
     reports that a device selection is required, emits no prompt escape
     sequences, and performs no device operation.
     */
    @Test(
        .disabled(
            "WDY-1949: missing cloud-device selection can only be observed after injecting valid isolated auth."
        )
    )
    func `reports missing device selection in non-interactive mode`() async throws {}

    /**
     Cloud-routed device commands validate the selected Wendy Cloud auth
     session before connecting to the broker. Missing or ambiguous auth fails
     before device state changes.
     */
    @Test
    func `requires cloud authentication before opening a tunnel`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await cli.sh("wendy cloud device logs Example --device target --json") { result in
                #expect(result.status.isFailure)
                #expect(result.stdout == "")
                #expect(result.stderr.contains("not logged in"))
                #expect(result.stderr.contains("wendy auth login"))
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
     Streams logs from the selected device and applies app, service, level, and
     severity filters before presenting entries.
     */
    @Test(
        .disabled(
            "WDY-1952: filtered log streaming needs seeded managed-agent container and telemetry records."
        )
    )
    func `streams device logs`() async throws {}

    /**
     An error-level JSON replay returns the selected app's recent stderr after
     another app writes to the same device. The two-batch tail excludes older
     requests and INFO output. When replay finishes, the process still serves HTTP.
     */
    @Test(
        .enabled(if: httpAppTestsEnabled && CloudReferenceFixture.enabled),
        .enabled(
            if: CloudReferenceFixture.brokerHostSupported,
            "Broker-only observation requires a local macOS CLI"
        )
    )
    func `replays recent errors from the selected HTTP app`() async throws {
        let scenario = try HTTPAppFixture.scenario()
        let target = try CloudReferenceFixture.target()
        try await scenario.runWithCloudObserver { cli, observer in
            try await CloudReferenceFixture.prepareLANObserver(
                observer,
                target: target,
                brokerOnly: CloudReferenceFixture.brokerOnly
            )
            try await HTTPAppFixture.withComposeApp(cli: cli) { app in
                // Read back each write before the next to produce distinct stored batches.
                let early = try await app.response(cli)
                _ = try await app.requireReplay(cli, containing: early)
                let middle = try await app.response(cli)
                _ = try await app.requireReplay(cli, containing: middle)
                let recent = try await app.response(cli)
                try #require(early.requests < middle.requests && middle.requests < recent.requests)
                let history = try await app.requireReplay(cli, containing: recent)
                let earlyError = "ERROR " + app.marker("stderr", early)
                try #require(
                    history.contains { $0.body.trimmingCharacters(in: .newlines) == earlyError }
                )

                try await HTTPAppFixture.withComposeApp(cli: cli) { other in
                    let noise = try await other.response(cli)
                    _ = try await other.requireReplay(cli, containing: noise)
                    let result = try await CloudReferenceFixture.readDevice(
                        observer,
                        [
                            "cloud", "device", "logs", "--app", app.app, "--level", "error",
                            "--tail", "2", "--no-follow",
                        ],
                        target: target,
                        brokerOnly: CloudReferenceFixture.brokerOnly
                    )
                    let entries = try HTTPAppFixture.decodeLogs(result.stdout)
                    let expectedMarkers = Set(
                        [middle, recent].map { "ERROR " + app.marker("stderr", $0) }
                    )
                    let returnedMarkers = Set(
                        entries.map { entry in
                            entry.body.last?.isNewline == true
                                ? String(entry.body.dropLast()) : entry.body
                        }
                    )
                    // The tail counts matching batches. Each can contain multiple records.
                    #expect(returnedMarkers == expectedMarkers)
                    #expect(
                        entries.allSatisfy {
                            $0.service == app.app + "_web" && $0.attributes?["stream"] == "stderr"
                                && $0.severity == "ERROR"
                        }
                    )
                    let after = try await app.response(cli, retryStartup: false)
                    #expect(after.instance == recent.instance)
                    #expect(after.requests > recent.requests)
                }
            }
            try await CloudReferenceFixture.preserved(observer)
        }
    }

    /**
     Cancelling log streaming closes the remote stream without changing app or
     device state.
     */
    @Test(
        .disabled(
            "WDY-1952: log cancellation cleanup needs a seeded stream and harness process control."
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
            try await cli.sh("wendy cloud device logs --bogus") { result in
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
            try await cli.sh("wendy cloud device logs one two") { result in
                #expect(result.status.isFailure)
                #expect(result.stdout == "")
                #expect(result.stderr.contains("accepts at most 1 arg(s), received 2"))
            }
        }
    }
}
