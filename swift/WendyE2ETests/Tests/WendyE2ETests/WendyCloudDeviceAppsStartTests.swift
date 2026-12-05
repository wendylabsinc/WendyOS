import Foundation
import Testing
import WendyE2ETesting

@Suite
struct `'wendy cloud device apps start'` {
    let scenario = CLIAndAgentScenario()

    /**
     Displays usage for `wendy cloud device apps start`. The output includes
     the command synopsis, local flags, inherited global flags, and concise
     descriptions. Help exits successfully, writes to stdout, emits no
     stderr, and leaves configuration, cache, project, cloud, and device
     state untouched.
     */
    @Test
    func `prints command help`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await cli.sh("wendy cloud device apps start --help") { result in
                #expect(result.status.isSuccess)
                #expect(result.stdout.contains("Start an application"))
                #expect(
                    result.stdout.contains(
                        "wendy cloud device apps start [app-name] [flags]"
                    )
                )
                #expect(result.stdout.contains("--detach"))
                #expect(result.stdout.contains("--cloud-grpc"))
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
            "WDY-1949/WDY-1952: explicit cloud-target startup needs isolated auth, tunnel, and seeded managed-agent application state."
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
            try await cli.sh(
                "wendy cloud device apps start example --device target --detach --json"
            ) { result in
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
            "WDY-1952: tunnel, connection, and incompatible-RPC failures need controllable seeded cloud and managed-agent responses."
        )
    )
    func `reports unreachable devices without partial success`() async throws {}

    /**
     Starts the named deployed application and streams container output until
     the app exits or the user cancels. Startup failure is reported as command
     failure.
     */
    @Test(
        .disabled(
            "WDY-1952: startup and streamed output need seeded cloud-managed application/container state plus process control."
        )
    )
    func `starts an application and streams output`() async throws {}

    /**
     An explicitly selected Dev app stopped through Cloud starts again with
     '--detach'. JSON acknowledges only that app and reports the documented
     restart policy. Cloud and independently authenticated LAN inventory agree
     on running, stopped and running states. The stopped endpoint refuses
     connections; the restarted endpoint serves the original app/version from
     a new process. An unrelated owned app keeps its process, inventory and
     serving behavior throughout. Only exact owned apps are removed afterward.

     Cloud RPCs use the Agent management channel with endpoint mTLS inside the
     relay, not raw per-port app forwarding. HTTP observations use the separate
     LAN session. A LAN fallback for a Cloud RPC fails the route assertion.
     This checks the reported restart policy, not persistence across a reboot.
     */
    @Test(
        .enabled(
            if: httpAppTestsEnabled && CloudReferenceFixture.enabled
                && ProcessInfo.processInfo.environment["WENDY_E2E_CLOUD_APP_LIFECYCLE"] == "true"
        ),
        .enabled(
            if: CloudReferenceFixture.brokerHostSupported,
            "Broker-only sandboxing requires a local macOS CLI; Linux must independently reach the relay"
        )
    )
    func `starts detached when requested`() async throws {
        let target = try CloudReferenceFixture.target()
        try #require(target.endpoint == "api.dev.wendy.sh:443")
        try #require(target.tenant == "45daaa8d-c04a-44b7-929e-b70aa6c124b9")
        try #require(target.asset == "b704d85a-fbf9-4ed2-ac9a-484c8d74de8b")
        try #require(target.pkiName == target.asset && target.name == "kb-jetson-orin-nano-03-dev")
        try #require(WendyE2EEnvironment.deviceAddress == "192.168.50.251")
        for key in [
            "WENDY_AGENT_SOCKET", "WENDY_CLOUD_INSECURE", "WENDY_BROKER_URL",
            "WENDY_E2E_CLOUD_LAN_ROUTE",
        ] {
            try #require((ProcessInfo.processInfo.environment[key] ?? "").isEmpty, "Unset \(key)")
        }
        try await HTTPAppFixture.scenario().runWithCloudObserver { cli, observer in
            var primaryError: (any Error)?
            do {
                try await CloudReferenceFixture.prepareLANObserver(
                    observer,
                    target: target,
                    brokerOnly: CloudReferenceFixture.brokerOnly
                )
                // Fail the route precondition before deploying or changing any app.
                _ = try await cloudInventory(observer, target: target)
                try await HTTPAppFixture.withComposeApp(cli: cli) { other in
                    try await HTTPAppFixture.withComposeApp(cli: cli) { app in
                        let original = try await app.response(cli)
                        let unrelated = try await other.response(cli)
                        let before = try await app.inventory(cli)
                        try #require(
                            try await cloudInventory(observer, target: target)
                                == before.sorted { $0.name < $1.name }
                        )
                        try app.requireState(before, "RUNNING", expectedVersion: nil)
                        let stopped = try await cloudCommand(
                            observer,
                            ["apps", "stop", app.app],
                            target: target
                        )
                        try #require(
                            try JSONDecoder().decode(
                                [String: String].self,
                                from: Data(stopped.stdout.utf8)
                            )
                                == ["app": app.app, "action": "stop", "status": "stopped"]
                        )
                        let stoppedInventory = try await cloudInventory(observer, target: target)
                        try app.requireState(stoppedInventory, "STOPPED", expectedVersion: nil)
                        try #require(
                            try await app.inventory(cli).sorted { $0.name < $1.name }
                                == stoppedInventory
                        )
                        try #require(
                            stoppedInventory.filter { $0.name != app.app }
                                == before.filter { $0.name != app.app }.sorted { $0.name < $1.name }
                        )
                        let stoppedProbe = """
                            import errno, socket
                            with socket.socket() as probe:
                                probe.settimeout(2)
                                result = probe.connect_ex(('192.168.50.251', \(app.port)))
                                if result != errno.ECONNREFUSED:
                                    raise OSError(result, 'stopped endpoint must return ECONNREFUSED; observed ' + errno.errorcode.get(result, str(result)))
                            """
                        try await cli.sh(
                            "python3 -I -c " + LocalCLIAssertions.quote(stoppedProbe)
                        )
                        let stillServing = try await other.response(cli, retryStartup: false)
                        try #require(
                            stillServing.instance == unrelated.instance
                                && stillServing.version == unrelated.version
                                && stillServing.requests > unrelated.requests
                        )
                        let started = try await cloudCommand(
                            observer,
                            ["apps", "start", app.app, "--detach"],
                            target: target
                        )
                        try #require(
                            try JSONDecoder().decode(
                                [String: String].self,
                                from: Data(started.stdout.utf8)
                            )
                                == [
                                    "app": app.app, "action": "start", "status": "started",
                                    "restartPolicy": "unless-stopped",
                                ]
                        )
                        // Detached success does not promise readiness; bounded startup
                        // polling is the existing fixture's documented behavior.
                        let restarted = try await app.response(cli)
                        try #require(UUID(uuidString: restarted.instance) != nil)
                        try #require(restarted.instance != original.instance)
                        let after = try await cloudInventory(observer, target: target)
                        try app.requireState(after, "RUNNING", expectedVersion: nil)
                        try #require(
                            try await app.inventory(cli).sorted { $0.name < $1.name } == after
                        )
                        try #require(after == before.sorted { $0.name < $1.name })
                        let otherAfter = try await other.response(cli, retryStartup: false)
                        try #require(
                            otherAfter.instance == unrelated.instance
                                && otherAfter.version == unrelated.version
                                && otherAfter.requests > stillServing.requests
                        )
                    }
                }
            } catch { primaryError = error }
            do { try await CloudReferenceFixture.preserved(observer) } catch {
                Issue.record("Cloud lifecycle fixture preservation failed: \(error)")
                primaryError = primaryError ?? error
            }
            if let primaryError { throw primaryError }
        }
    }

    private func cloudCommand(
        _ observer: WendyE2ESession,
        _ arguments: [String],
        target: CloudReferenceFixture.Target
    ) async throws -> WendyE2EShellResult {
        let result = try await LocalCLIAssertions.run(
            observer,
            ["cloud", "device"] + arguments + target.flags,
            exit: 0,
            brokerOnly: CloudReferenceFixture.brokerOnly
        )
        try #require(
            CloudReferenceFixture.brokerReadSucceeded(
                success: result.status.isSuccess,
                stderr: result.normalizedStderr,
                deviceName: target.name
            ),
            "Require only the selected Dev target's Cloud tunnel notice; LAN fallback is not Cloud execution"
        )
        return result
    }

    private func cloudInventory(
        _ observer: WendyE2ESession,
        target: CloudReferenceFixture.Target
    ) async throws -> [HTTPAppFixture.App] {
        let result = try await cloudCommand(observer, ["apps", "list"], target: target)
        return try JSONDecoder().decode([HTTPAppFixture.App].self, from: Data(result.stdout.utf8))
            .sorted { $0.name < $1.name }
    }

    /**
     A missing app name or unknown deployed app produces a usage or not-found
     diagnostic and no new container is created.
     */
    @Test(
        .disabled(
            "WDY-1952: unknown-application behavior needs seeded cloud-managed application/container state."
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
            try await cli.sh("wendy cloud device apps start example --bogus") { result in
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
            try await cli.sh("wendy cloud device apps start one two") { result in
                #expect(result.status.isFailure)
                #expect(result.stdout == "")
                #expect(result.stderr.contains("accepts at most 1 arg(s), received 2"))
            }
        }
    }
}
