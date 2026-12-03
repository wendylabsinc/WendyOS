import Foundation
import Testing
import WendyE2ETesting

@Suite
struct `'wendy device update'` {
    let scenario = CLIAndAgentScenario()

    /**
     Displays usage for `wendy device update`. The output includes the command
     synopsis, local flags, inherited global flags, and concise
     descriptions. Help exits successfully, writes to stdout, emits no
     stderr, and leaves configuration, cache, project, cloud, and device
     state untouched.
     */
    @Test
    func `prints command help`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await cli.sh("wendy device update --help") { result in
                #expect(result.status.isSuccess)
                #expect(result.stdout.contains("Updates the agent binary on the device"))
                #expect(result.stdout.contains("wendy device update [flags]"))
                #expect(result.stdout.contains("--binary"))
                #expect(result.stdout.contains("--nightly"))
                #expect(result.stdout.contains("--artifact-url"))
                #expect(result.stdout.contains("--pr"))
                #expect(result.stdout.contains("--yes"))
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
            "WDY-1952: explicit-target update needs a disposable seeded agent and isolated release/artifact fixtures."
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
            try await cli.sh("wendy device update --json") { result in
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
            "WDY-1952: connection and incompatible-RPC failures need a disposable seeded agent with controllable responses."
        )
    )
    func `reports unreachable devices without partial success`() async throws {}

    /**
     Downloads the selected agent release, verifies it, uploads it to the
     device, and reports the installed version after update.
     */
    @Test(
        .disabled(
            "WDY-1952: release update needs isolated downloads and a disposable agent restart/reconnect target."
        )
    )
    func `updates the device agent from the latest release`() async throws {}

    /**
     Upload a local Agent binary to a disposable Linux device. The device installs
     and runs the uploaded executable, and the CLI reconnects successfully. The
     app and its peer keep serving from their original processes. The app retains
     its volume bytes and its reported inventory version across the update and a
     subsequent ordinary app stop/start.
     JSON mode completes the Agent update without starting an OS update.
     */
    @Test(.enabled(if: ProcessInfo.processInfo.environment["WENDY_E2E_AGENT_BINARY_UPDATE"] == "true"))
    func `uploads a local binary when requested`() async throws {
        let agent = AgentLifecycleFixture(binaryUpdate: true)
        let scenario = CLIAndAgentScenario(
            before: { cli, _ in try await agent.prepare(cli) },
            after: { cli, _ in try await agent.clean(cli) }
        )
        try await scenario.run(authenticated: false, ownsAgentLifecycle: true) { cli, _ in
            try await agent.start(cli)
            try await HTTPAppFixture.withPersistedDeployment(cli) { app in
                let original = try await app.response(cli)
                let bytes = try await app.writeFreshRecord(cli, process: original)
                try await HTTPAppFixture.withComposeApp(cli: cli) { peer in
                    let appTask = try await agent.servingTask(app, on: cli)
                    let peerTask = try await agent.servingTask(peer, on: cli)
                    let before = try await app.inventory(cli)
                    let owned = before.filter { $0.name == app.app }
                    try #require(owned.count == 1, "Exactly one owned app must be listed before the update")
                    let inventoryVersion = try #require(owned[0].version)
                    try #require(!inventoryVersion.isEmpty)
                    try await app.requireVolumeOwners(cli, owners: [app.app])

                    try await agent.uploadAndReconnect(cli)

                    try await app.requireRestoredApps(cli, before)
                    let running = try await app.response(cli, retryStartup: false)
                    try #require(running.instance == original.instance && running.requests > original.requests)
                    try await app.requireRecord(cli, process: running, bytes: bytes)
                    try await app.requireVolumeOwners(cli, owners: [app.app])
                    try #require(try await agent.servingTask(app, on: cli) == appTask)
                    try #require(try await agent.servingTask(peer, on: cli) == peerTask)

                    try await app.stop(cli, expectedVersion: inventoryVersion)
                    try await app.start(cli)
                    let started = try await app.response(cli)
                    try await app.requireState(cli, "RUNNING", expectedVersion: inventoryVersion)
                    try #require(started.instance != original.instance)
                    try await app.requireRecord(cli, process: started, bytes: bytes)
                    try #require(try await agent.servingTask(peer, on: cli) == peerTask)
                }
            }
            try await agent.stop(cli)
        }
    }

    /**
     `--nightly` selects a prerelease agent build and reports that prerelease
     channel in output.
     */
    @Test(.disabled("WDY-1952: nightly selection needs isolated release and OS manifest fixtures."))
    func `uses nightly releases when requested`() async throws {}

    /**
     Download, verification, upload, or restart failures report the failing
     stage and do not claim the update completed.
     */
    @Test(
        .disabled(
            "WDY-1952: failure preservation needs controllable download/upload/restart stages on a disposable agent."
        )
    )
    func `preserves the running agent on failed update`() async throws {}

    /**
     Rejects flags that are not part of the command's documented interface.

     The command reports a usage error on stderr and does not perform the
     requested operation.
     */
    @Test
    func `rejects undocumented flags`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await cli.sh("wendy device update --bogus") { result in
                #expect(result.status.isFailure)
                #expect(result.stdout == "")
                #expect(result.stderr.contains("unknown flag"))
            }
        }
    }

    /**
     Rejects requests that combine `--pr` with another OS artifact source or
     with `--json` (which skips the OS-update step entirely).

     Source validation fails before device discovery, downloading, or
     contacting update services, so no device or authentication is needed.
     */
    @Test
    func `rejects conflicting artifact sources locally`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await cli.sh(
                "wendy device update --pr 123 --artifact-url https://example.invalid/update.wendy"
            ) { result in
                #expect(result.status.isFailure)
                #expect(result.stdout == "")
                #expect(result.stderr.contains("--pr cannot be combined"))
            }
            try await cli.sh("wendy device update --pr 123 --json") { result in
                #expect(result.status.isFailure)
                #expect(result.stdout == "")
                #expect(result.stderr.contains("--pr cannot be combined with --json"))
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
            "WDY-1934: 'wendy device update' silently accepts positional arguments because the leaf command has no cobra.NoArgs validator."
        )
    )
    func `rejects undocumented positional arguments`() async throws {}
}
