import Foundation
import Testing
import WendyE2ETesting

@Suite
struct `'wendy cloud tunnel'` {
    let scenario = CLIAndAgentScenario()
    /**
     Displays usage for `wendy cloud tunnel`. The output includes the command
     synopsis, local flags, inherited global flags, and concise
     descriptions. Help exits successfully, writes to stdout, emits no
     stderr, and leaves configuration, cache, project, cloud, and device
     state untouched.
     */
    @Test
    func `prints command help`() async throws {
        // AI: Review the full help output as CLI documentation for a networking
        // command. Flag confusing port-mapping wording, missing safety cues,
        // duplicated global flags, or formatting that would make setup hard.
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await cli.sh("wendy cloud tunnel --help") { result in
                let stdout = result.stdout

                #expect(result.status.isSuccess)
                #expect(
                    stdout.contains(
                        "forwards each connection through the Wendy Cloud tunnel broker"
                    )
                )
                #expect(stdout.contains("Usage:"))
                #expect(
                    stdout.contains(
                        "wendy cloud tunnel [<local-port>:<remote-port>[/udp]] [flags]"
                    )
                )
                #expect(stdout.contains("--broker-url"))
                #expect(stdout.contains("--cloud-grpc"))
                #expect(stdout.contains("--device"))
                #expect(stdout.contains("--help"))
                #expect(stdout.contains("--json"))
                #expect(result.stderr == "")
            }
        }
    }

    /**
     An explicit Dev Cloud selector forwards two fresh HTTP challenges to a
     uniquely owned app. Each reply identifies the independently observed app,
     process and fixture protocol, echoes its fresh nonce and advances its
     request counter. An unrelated owned app keeps serving from the same
     process with unchanged inventory. SIGINT closes the exact CLI-owned
     loopback listener; a bind/listen/connect control verifies the endpoint is
     reusable. Configuration and credentials remain unchanged.

     Deferred: AAA v0.27 section 5.8 requires endpoint mTLS inside the relay.
     The current app-port route forwards HTTP directly into relay frames.
     Functional HTTP identity cannot prove that transport requirement, and the
     Companion per-port exception does not authorize a CLI exception.
     */
    @Test(
        .disabled(
            "AAA v0.27 section 5.8: CLI raw app-port relay lacks endpoint mTLS; no CLI exception. Review the corrected route before enabling."
        ),
        .enabled(if: httpAppTestsEnabled && CloudReferenceFixture.enabled)
    )
    func `forwards fresh owned app replies and closes its exact listener`() async throws {
        let target = try CloudReferenceFixture.target()
        try #require(target.endpoint == "api.dev.wendy.sh:443")
        try #require(target.tenant == "45daaa8d-c04a-44b7-929e-b70aa6c124b9")
        try #require(target.asset == "b704d85a-fbf9-4ed2-ac9a-484c8d74de8b")
        try #require(target.pkiName == target.asset && target.name == "kb-jetson-orin-nano-03-dev")
        try #require(WendyE2EEnvironment.deviceAddress == "192.168.50.251")
        for key in ["WENDY_AGENT_SOCKET", "WENDY_CLOUD_INSECURE", "WENDY_BROKER_URL"] {
            try #require((ProcessInfo.processInfo.environment[key] ?? "").isEmpty, "Unset \(key)")
        }
        let script = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
            .deletingLastPathComponent().deletingLastPathComponent()
            .deletingLastPathComponent().deletingLastPathComponent()
            .appendingPathComponent(".github/ci-tests/http-app-loop/cloud_tunnel_contract.py").path
        try await HTTPAppFixture.scenario().runWithCloudObserver { cli, observer in
            var primaryError: (any Error)?
            do {
                try await CloudReferenceFixture.prepareLANObserver(
                    observer,
                    target: target,
                    brokerOnly: false
                )
                try await cli.sh(
                    #"umask 077; cp "$HOME/.wendy/config.json" .cloud-tunnel-lan-before.json"#
                )
                try await HTTPAppFixture.withComposeApp(cli: cli) { other in
                    try await HTTPAppFixture.withComposeApp(cli: cli) { app in
                        let direct = try await app.response(cli)
                        let unrelated = try await other.response(cli)
                        let inventory = try await app.inventory(cli)
                        let arguments = [
                            "--endpoint", target.endpoint, "--tenant", target.tenant,
                            "--asset", target.asset, "--app", app.app,
                            "--instance", direct.instance, "--remote-port", String(app.port),
                            "--minimum-requests", String(direct.requests),
                        ].map(LocalCLIAssertions.quote).joined(separator: " ")
                        try await observer.sh(
                            "python3 -I \(LocalCLIAssertions.quote(script)) \(arguments)"
                        )
                        #expect(try await app.inventory(cli) == inventory)
                        let after = try await other.response(cli, retryStartup: false)
                        #expect(after.app == unrelated.app && after.version == unrelated.version)
                        #expect(after.instance == unrelated.instance)
                        #expect(after.requests > unrelated.requests)
                        let survived = try await app.response(cli, retryStartup: false)
                        #expect(survived.instance == direct.instance)
                        #expect(survived.requests >= direct.requests + 3)
                    }
                }
            } catch { primaryError = error }
            do {
                try await CloudReferenceFixture.preserved(observer)
            } catch { primaryError = primaryError ?? error }
            do {
                try await cli.sh(
                    #"trap 'rm -f .cloud-tunnel-lan-before.json' EXIT; cmp -s .cloud-tunnel-lan-before.json "$HOME/.wendy/config.json""#
                )
            } catch { primaryError = primaryError ?? error }
            if let primaryError { throw primaryError }
        }
    }

    /**
     A nonnumeric mapping fails before auth or route discovery and does not
     announce a listener.
     */
    @Test
    func `rejects invalid port mappings before listening`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await cli.sh("wendy cloud tunnel notaport") { result in
                let stderr = result.stderr

                #expect(!result.status.isSuccess)
                #expect(result.stdout == "")
                #expect(stderr.contains("invalid port"))
                #expect(stderr.contains("notaport"))
                #expect(!stderr.contains("Fetching device list"))
                #expect(!stderr.contains("Forwarding"))
            }
        }
    }

    /**
     Out-of-range, zero, empty-component and unknown-protocol mappings fail
     before auth or route discovery in text and JSON modes. Reachable Cloud
     and saved-default observers see no connections; their handshake controls
     pass. The signed-out config, trust state and project remain byte-for-byte
     unchanged.
     */
    @Test
    func `rejects malformed mappings without contacting either route`() async throws {
        try await scenario.run(authenticated: false) { cli, _ in
            try await LocalCLIAssertions.prepare(cli)
            for mapping in [
                "0:80", "65536:80", "8080:0", "8080:65536", ":80", "8080:", "8080:80/sctp",
            ] {
                for format in ["--json", "--json=false"] {
                    let result = try await LocalCLIAssertions.run(
                        cli,
                        [
                            "cloud", "tunnel", mapping, "--cloud-grpc", "127.0.0.1:1",
                            "--device", "explicit-invalid-device", format,
                        ],
                        exit: 1,
                        monitorNetwork: true,
                        monitorSavedDefault: true
                    )
                    #expect(result.stdout.isEmpty)
                    #expect(
                        result.stderr.contains(
                            mapping.contains("/sctp") ? "unknown protocol" : "invalid port"
                        )
                    )
                    #expect(!result.stderr.contains("Fetching device list"))
                    #expect(!result.stderr.contains("Forwarding"))
                    try await LocalCLIAssertions.unchanged(cli)
                }
            }
        }
    }

    /**
     A genuinely signed-out invocation with an explicit route reports the
     missing login before contacting Cloud or a saved LAN default. The chosen
     local endpoint remains closed and reusable; real handshake controls check
     both the route observers and the local-listener probe. No live auth is
     copied, and config, trust state and project remain unchanged.
     */
    @Test
    func `rejects signed-out forwarding without leaving a listener`() async throws {
        // AI: Judge whether the failure is actionable for a user who expected a
        // tunnel to start. The output should make the auth problem obvious and
        // should not imply that a listener or forwarding session remains active.
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await LocalCLIAssertions.prepare(cli)
            let probe = """
                import pathlib, socket
                with socket.socket() as listener:
                    listener.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
                    listener.bind(('127.0.0.1', 0))
                    listener.listen()
                    port = listener.getsockname()[1]
                    with socket.create_connection(('127.0.0.1', port), timeout=1):
                        accepted, _ = listener.accept()
                        accepted.close()
                    pathlib.Path('tunnel-local-port').write_text(str(port))
                """
            try await cli.sh(
                posix: "python3 -I -c \(LocalCLIAssertions.quote(probe))",
                power: "python -I -c \(LocalCLIAssertions.powerQuote(probe))"
            )
            let port = try #require(
                Int(try await LocalCLIAssertions.read(cli, path: "tunnel-local-port"))
            )
            for format in ["--json", "--json=false"] {
                let result = try await LocalCLIAssertions.run(
                    cli,
                    [
                        "cloud", "tunnel", "\(port):80", "--cloud-grpc", "127.0.0.1:1",
                        "--device", "explicit-invalid-device", format,
                    ],
                    exit: 3,
                    monitorNetwork: true,
                    monitorSavedDefault: true
                )
                if format == "--json" {
                    try LocalCLIAssertions.error(
                        result,
                        code: "auth_required",
                        exit: 3,
                        message: "not logged in"
                    )
                }
                #expect(result.stdout.isEmpty)
                #expect(result.stderr.contains("not logged in"))
                #expect(result.stderr.contains("wendy auth login"))
                #expect(!result.stderr.contains("Forwarding"))
                #expect(!result.stderr.contains("Press Ctrl+C"))
                let closed = """
                    import socket
                    with socket.socket() as probe:
                        probe.settimeout(1)
                        assert probe.connect_ex(('127.0.0.1', \(port))) != 0, 'listener remains open'
                    with socket.socket() as listener:
                        listener.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
                        listener.bind(('127.0.0.1', \(port)))
                        listener.listen()
                        with socket.create_connection(('127.0.0.1', \(port)), timeout=1):
                            accepted, _ = listener.accept()
                            accepted.close()
                    """
                try await cli.sh(
                    posix: "python3 -I -c \(LocalCLIAssertions.quote(closed))",
                    power: "python -I -c \(LocalCLIAssertions.powerQuote(closed))"
                )
                try await LocalCLIAssertions.unchanged(cli)
            }
        }
    }
}
