import Foundation
import Testing
import WendyE2ETesting

@Suite
struct `'wendy cloud device volumes list'` {
    let scenario = CLIAndAgentScenario()

    /**
     Displays usage for `wendy cloud device volumes list`. The output includes
     the command synopsis, local flags, inherited global flags, and concise
     descriptions. Help exits successfully, writes to stdout, emits no
     stderr, and leaves configuration, cache, project, cloud, and device
     state untouched.
     */
    @Test
    func `prints command help`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await cli.sh("wendy cloud device volumes list --help") { result in
                #expect(result.status.isSuccess)
                #expect(result.stdout.contains("List persistent volumes"))
                #expect(result.stdout.contains("wendy cloud device volumes list [flags]"))
                #expect(result.stdout.contains("--cloud-grpc"))
                #expect(result.stdout.contains("--broker-url"))
                #expect(result.stdout.contains("--device"))
                #expect(result.stdout.contains("--json"))
                #expect(result.stderr == "")
            }
        }
    }

    /**
     `--device` selects the cloud device and skips local discovery and pickers.
     */
    @Test(
        .disabled(
            "WDY-1949: explicit cloud-device selection needs isolated auth and tunnel fixtures."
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
            try await cli.sh("wendy cloud device volumes list --device example --json") { result in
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
            "WDY-1952: tunnel and incompatible-RPC failures need seeded cloud and managed-agent responses."
        )
    )
    func `reports unreachable devices without partial success`() async throws {}

    /**
     Displays persistent volumes with names, paths, sizes, owning applications,
     and usage metadata when available.
     */
    @Test(
        .disabled(
            "WDY-1952: volume inventory needs seeded cloud tunnel and managed-agent storage state."
        )
    )
    func `lists persistent volumes`() async throws {}

    /**
     The selected Cloud device and its LAN address list the same populated
     volume. Each inventory identifies its owning app and accounts for at
     least the bytes that the app wrote.
     */
    @Test(
        .enabled(if: httpAppTestsEnabled && CloudReferenceFixture.enabled),
        .enabled(
            if: CloudReferenceFixture.brokerHostSupported,
            "Broker-only observation requires a local macOS CLI"
        )
    )
    func `lists the same populated volume and owning app as the LAN device`() async throws {
        try await HTTPAppFixture.withPersistedApp(brokerOnly: CloudReferenceFixture.brokerOnly) {
            app,
            cli,
            observer,
            target in
            let volume = try #require(app.volume)
            let process = try await app.response(cli)
            let bytes = try await app.writeFreshRecord(cli, process: process)
            do {
                let lan = try await app.volumes(cli)
                await volume.checkInventory(
                    lan,
                    owner: app.app,
                    route: "LAN",
                    minimumSize: bytes.count
                )
                let result = try await CloudReferenceFixture.readDevice(
                    observer,
                    ["cloud", "device", "volumes", "list"],
                    target: target,
                    brokerOnly: CloudReferenceFixture.brokerOnly
                )
                let cloud = try JSONDecoder().decode(
                    [HTTPAppFixture.Volume].self,
                    from: Data(result.stdout.utf8)
                )
                await volume.checkInventory(
                    cloud,
                    owner: app.app,
                    route: "Cloud",
                    minimumSize: bytes.count
                )
            } catch {
                await volume.retain("Active volume inventory unverified: \(error)")
                throw error
            }
        }
    }

    /**
     With `--json`, emits volume objects with stable name, path, size, and
     owner fields. No volumes is a successful empty result.
     */
    @Test(
        .disabled(
            "WDY-1952: JSON volume schema needs seeded cloud tunnel and managed-agent storage state."
        )
    )
    func `prints JSON volume inventory`() async throws {}

    /**
     Rejects flags that are not part of the command's documented interface.

     The command reports a usage error on stderr and does not perform the
     requested operation.
     */
    @Test
    func `rejects undocumented flags`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await cli.sh("wendy cloud device volumes list --bogus") { result in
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
            "WDY-1934: 'wendy cloud device volumes list' silently accepts positional arguments because the mirrored leaf command has no cobra.NoArgs validator."
        )
    )
    func `rejects undocumented positional arguments`() async throws {}
}
