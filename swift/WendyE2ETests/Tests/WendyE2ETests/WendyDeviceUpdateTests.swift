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
     `--binary` skips release download and uploads the provided local agent
     binary after validating that it is readable.
     */
    @Test(
        .disabled(
            "WDY-1952: local binary upload needs an architecture fixture and disposable agent restart/reconnect target."
        )
    )
    func `uploads a local binary when requested`() async throws {}

    /**
     Run `wendy device update --binary <path>` against a pinned OTA manifest
     and an OS artifact whose bundled Agent has a different digest from the
     requested binary. After reboot, have the target report an OS build that
     differs from the expected build so the CLI's build check fails.

     Once the command finishes, independently inspect the running Agent on the
     reconnected target. Its executable digest must match the requested binary.
     [WDY-4460 — `wendy device update --binary` leaves the device on the bundled agent when the OS build check fails](https://linear.app/wendylabsinc/issue/WDY-4460)
     */
    @Test(
        .disabled(
            "WDY-1944: needs protected hosted OTA with a pinned manifest and artifact, a controlled build mismatch, reboot/reconnect and independent running Agent identification."
        )
    )
    func `'--binary' leaves the requested Agent running after an OS build mismatch`() async throws {
        // TODO: verify the post-update executable digest with the hosted fixture (WDY-1944, WDY-4460).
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
