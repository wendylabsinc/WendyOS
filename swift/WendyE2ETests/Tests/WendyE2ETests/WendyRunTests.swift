import Foundation
import Testing
import WendyE2ETesting

@Suite
struct `'wendy run'` {
    let scenario = CLIAndAgentScenario()



    @Test(.enabled(if: BridgeAppFixture.selectedMode == .egress, "Requires a disconnected private bridge fixture"))
    func `downloads a file through app bridge egress without publishing its listener`() async throws {
        let fixture = BridgeAppFixture(.egress)
        try await CLIAndAgentScenario(
            before: { try await fixture.prepare($0, $1) },
            after: { cli, _ in try await fixture.cleanup(cli) }
        ).run(authenticated: false) { cli, _ in
            try await fixture.checkEndpoint(cli)
            let network = try await fixture.deploy(cli)
            try await fixture.transfer(cli, network: network)
            try await fixture.cleanup(cli)
            try await fixture.checkEndpoint(cli)
        }
    }

    @Test(.enabled(if: BridgeAppFixture.selectedMode == .avahi, "Requires the private Avahi runtime and pinned client image"))
    func `discovers a private Avahi file service and withdraws its registration`() async throws {
        let fixture = BridgeAppFixture(.avahi)
        try await CLIAndAgentScenario(
            before: { try await fixture.prepare($0, $1) },
            after: { cli, _ in try await fixture.cleanup(cli) }
        ).run(authenticated: false) { cli, _ in
            let network = try await fixture.deploy(cli)
            try await fixture.transfer(cli, network: network)
        }
    }

    /**
     A worker reaches its API by service name on the app's private network.
     Both services restart as new processes and can exchange fresh HTTP bytes
     again. A separate host app serves requests throughout the lifecycle.
     */
    @Test(.enabled(if: NetworkAppFixture.enabled))
    func `reaches an isolated API by name before and after group restart`() async throws {
        let fixture = NetworkAppFixture(isolated: true)
        try await CLIAndAgentScenario(
            before: { try await fixture.prepare($0, $1) },
            after: { cli, _ in try await fixture.cleanup(cli) }
        ).run(authenticated: false) { cli, _ in
            let host = await fixture.host
            let app = await fixture.app
            try await fixture.deploy(cli, peer: true)
            _ = try await fixture.observe(cli, ["host", host])
            let peer = try await fixture.request(cli, to: "127.0.0.1", port: 18080, owner: host)
            try await fixture.deploy(cli)

            func exchange(_ rows: [String: NetworkAppFixture.Service]) async throws -> UUID {
                let api = try #require(rows["api"])
                let worker = try #require(rows["worker"])
                let reply = try await fixture.request(
                    cli,
                    from: app + "_worker",
                    to: "api",
                    port: 8080,
                    owner: app
                )
                try #require(reply.resolved == api.ip && reply.client == worker.ip)
                try #require(worker.apiAliases == [api.ip])
                try await fixture.requireRefused(cli, port: 8080)
                try await fixture.requireRefused(cli, address: api.gateway, port: 8080)
                return reply.instance
            }

            let original = try await fixture.services(cli)
            let first = try await exchange(original)
            try await fixture.stop(cli)
            _ = try await fixture.observe(cli, ["stopped", app])
            let during = try await fixture.request(cli, to: "127.0.0.1", port: 18080, owner: host)
            try #require(during.instance == peer.instance && during.requests > peer.requests)
            try await fixture.start(cli)
            let services = try await fixture.services(cli)
            for service in ["api", "worker"] {
                try #require(original[service]?.process != services[service]?.process)
            }
            let restarted = try await exchange(services)
            try #require(restarted != first)
            try await fixture.remove(cli)
            _ = try await fixture.observe(cli, ["removed", app])
            let after = try await fixture.request(cli, to: "127.0.0.1", port: 18080, owner: host)
            try #require(after.instance == peer.instance && after.requests > during.requests)
        }
    }

    /**
     A single service with explicit offline networking can serve its own
     loopback client. The host's live HTTP service is unreachable from that
     app and continues serving the host after the offline app is removed.
     */
    @Test(.enabled(if: NetworkAppFixture.enabled))
    func `keeps an offline service on its own loopback beside a live host service`() async throws {
        let fixture = NetworkAppFixture(isolated: false)
        try await CLIAndAgentScenario(
            before: { try await fixture.prepare($0, $1) },
            after: { cli, _ in try await fixture.cleanup(cli) }
        ).run(authenticated: false) { cli, _ in
            let app = await fixture.app
            let host = await fixture.host
            try await fixture.deploy(cli, peer: true)
            _ = try await fixture.observe(cli, ["host", host])
            let peer = try await fixture.request(cli, to: "127.0.0.1", port: 18080, owner: host)
            try await fixture.deploy(cli)
            _ = try await fixture.observe(cli, ["offline", app])
            _ = try await fixture.request(cli, from: app, to: "127.0.0.1", port: 8080, owner: app)
            try await fixture.requireRefused(cli, from: app, port: 18080)
            try await fixture.requireRefused(cli, port: 8080)
            try await fixture.remove(cli)
            let after = try await fixture.request(cli, to: "127.0.0.1", port: 18080, owner: host)
            try #require(after.instance == peer.instance && after.requests > peer.requests)
        }
    }
    /**
     Runs a finite Dockerfile application attached to the local Docker target.
     Its stdout and stderr retain their exact application lines and stream routing;
     the inspected Wendy-managed container exits cleanly from the built ARM64 image.
     Editing source and running again produces new output, image and container,
     removes the previous owned container, and preserves the manifest, Dockerfile,
     unrelated project content and a live HTTP sentinel's identity and process.
     Requires the same private Linux daemon fixture as the direct LLB journey.
     Natural completion is tested; provider cancellation has no cleanup guarantee.
     */
    @Test(.enabled(if: DockerTargetFixture.enabled, "Requires an isolated Linux Docker fixture"))
    func `runs and replaces a finite app on the local Docker target`() async throws {
        let fixture = DockerTargetFixture()
        try await fixture.scenario.run(authenticated: false) { cli, _ in
            try await fixture.run(cli, revision: "first")
            try await fixture.editSource(cli)
            try await fixture.run(cli, revision: "second")
        }
    }

    /**
     A Compose deployment builds each service with its own release value.
     Redeploying the same inputs with repeated build arguments replaces both
     images and serving processes with the last requested value.
     */
    @Test(.enabled(if: managedHTTPAppTestsEnabled && ProcessInfo.processInfo.environment["WENDY_E2E_SOURCE_BUILD"] == "true"))
    func `redeploys both Compose services with the last build argument`() async throws {
        let resources = HTTPBuildResources()
        try await HTTPAppFixture.runDirect(managedAfter: { cli, _ in try await resources.clean(cli) }) { cli, _ in
            try #require(!WendyE2EEnvironment.parallel && cli.machine.os == .linux)
            try await cli.sh("""
                test -z "${DOCKER_CONTEXT:-}${DOCKER_HOST:-}${DOCKER_CONFIG:-}" &&
                test -z "${BUILDX_CONFIG:-}${BUILDX_BUILDER:-}${BUILDKIT_HOST:-}${WENDY_BUILDKIT_HOST:-}" &&
                test -z "${CONTAINERD_ADDRESS:-}${CONTAINERD_NAMESPACE:-}${WENDY_AGENT_SOCKET:-}"
                """)
            try await HTTPAppFixture.withComposeApp(cli: cli) { peer in
                let original = try await peer.response(cli)
                try await HTTPAppFixture.withProject(cli: cli, imageMayBeImported: false) { app in
                    let port = try await HTTPAppFixture.allocateManagedPort(cli, excluding: app.port)
                    try await resources.claim(cli, app: app, project: .composeArguments(port))
                    let driver = HTTPAppFixture.supportDirectory.appendingPathComponent("compose_build_args.py").path
                    let args = [driver, app.app, String(app.port), String(port), peer.app, String(peer.port),
                                HTTPAppFixture.prebuiltImage].map(HTTPAppFixture.quote).joined(separator: " ")
                    try await cli.sh("""
                        env DOCKER_HOST=unix:///run/docker.sock WENDY_BUILDX_BUILDER=\(app.app) \
                        XDG_CACHE_HOME="$HOME/cache-\(app.app)" python3 -IB \(args) \
                        \(app.command) run --builder docker --detach --no-restart --skip-cloud-registration
                        """)
                }
                try await resources.clean(cli)
                let remaining = try await peer.response(cli, retryStartup: false)
                try #require(remaining.instance == original.instance && remaining.requests > original.requests)
            }
        }
    }

    /**
     An attached services-map deployment starts fast even while its dependency
     slow is running with its readiness port closed. The fast and app-level CLI
     hooks run exactly once before release. An exec into slow opens its gate,
     then its own hook receives that service's HTTP identity. Ctrl-C reaps the
     attached run and its still-running fast hook.
     */
    @Test(.enabled(if: managedHTTPAppTestsEnabled && ProcessInfo.processInfo.environment["WENDY_E2E_SOURCE_BUILD"] == "true"))
    func `isolates attached service readiness and app-level postStart hooks`() async throws {
        #if os(Linux) || os(macOS)
        let resources = HTTPBuildResources()
        try await HTTPAppFixture.runDirect(managedAfter: { cli, _ in try await resources.clean(cli) }) { cli, _ in
            try #require(!WendyE2EEnvironment.parallel && cli.machine.os == .linux)
            for key in [
                "DOCKER_CONTEXT", "DOCKER_HOST", "DOCKER_CONFIG", "BUILDX_CONFIG",
                "BUILDKIT_HOST", "WENDY_BUILDKIT_HOST",
            ] {
                try #require((ProcessInfo.processInfo.environment[key] ?? "").isEmpty, "Unexpected \(key)")
            }
            try await HTTPAppFixture.withProject(cli: cli, imageMayBeImported: false) { app in
                let slow = try await HTTPAppFixture.allocateManagedPort(cli, excluding: app.port)
                try await resources.claim(cli, app: app, project: .serviceHooks(slow))
                let driver = HTTPAppFixture.supportDirectory.appendingPathComponent("service_hooks.py").path
                let run = "\(app.command) run --prefix \(app.app) --builder docker --skip-cloud-registration --no-restart"
                let command = """
                    env WENDY_BUILDX_BUILDER=\(app.app) DOCKER_HOST=unix:///run/docker.sock \
                    XDG_CACHE_HOME="$HOME/cache-\(app.app)" python3 -I \(HTTPAppFixture.quote(driver)) \
                    run \(app.app) \(app.port) \(slow) \(HTTPAppFixture.prebuiltImage) \(run)
                    """
                let receipt = try await cli.withProcess(
                    executable: "/bin/sh", arguments: ["-c", "exec " + command],
                    timeoutSeconds: 370, terminationGraceSeconds: 20
                ) { hooks in
                    // The fixture requests release only after observing both early hooks and the closed slow port.
                    let deadline = ContinuousClock.now + .seconds(255)
                    var request = Data()
                    while request.last != 0x0a {
                        guard let chunk = try await hooks.readStdout(deadline: deadline) else {
                            throw MCPFailure("Hook driver exited before requesting release: " +
                                String(decoding: try await hooks.stderrSnapshot(), as: UTF8.self))
                        }
                        request.append(contentsOf: chunk)
                        try #require(request.count <= 16_384)
                    }
                    let gate = try MCPClient.frameObject(request)
                    try #require(gate["app"] as? String == app.app)
                    let program = try #require(gate["program"] as? String)
                    try await withMCP(cli) { mcp, _ in
                        try await mcp.connect(HTTPAppFixture.managedSelector)
                        let exec = try await mcp.object("container_exec", [
                            "app_name": app.app + "_slow", "command": ["python3", "-c", program],
                            "timeout_seconds": 10,
                        ])
                        try #require(MCPClient.integer(exec["exit_code"]) == 0)
                        try #require(MCPClient.boolean(exec["truncated"]) == false && exec["stderr"] as? String == "")
                        let body = try #require(exec["stdout"] as? String)
                        let release = try MCPClient.frameObject(Data(body.utf8))
                        try #require(release["app"] as? String == app.app && release["service"] as? String == "slow")
                        let started = try #require(MCPClient.integer(release["started"]))
                        let released = try #require(MCPClient.integer(release["released"]))
                        try #require(started > 0 && released > started && released - started < 120_000_000_000)
                        let disconnected = try await mcp.text("device_disconnect")
                        try #require(disconnected == "disconnected")
                        var data = try JSONSerialization.data(withJSONObject: release)
                        data.append(0x0a)
                        try await hooks.write(Array(data), deadline: .now + .seconds(5))
                    }
                    try await hooks.closeStdin()
                    let exit = try await hooks.wait(deadline: .now + .seconds(75))
                    try #require(exit.isSuccess, "Service hook driver exit: \(exit)")
                    let output = Data(try await hooks.stdoutSnapshot())
                    let lines = output.split(separator: 0x0a)
                    try #require(lines.count == 2)
                    return try JSONDecoder().decode(ServiceHookReceipt.self, from: Data(lines[1]))
                }
                #expect(receipt.fast.app == app.app && receipt.slow.app == app.app)
                #expect(receipt.fast.version == "fast" && receipt.slow.version == "slow")
                #expect(receipt.fast.instance != receipt.slow.instance)
                #expect(receipt.hooks["group"]?.service == "")
                for name in ["fast", "slow"] { #expect(receipt.hooks[name]?.service == name) }
                #expect(receipt.hooks["fast"]?.pid == receipt.fastHookPID)
            }
        }
        #endif
    }

    /**
     A named persistent volume keeps the bytes written by the running app.
     Restarting the app and deploying a changed version each start a new
     process that reads the original record without receiving it again.
     */
    @Test(
        .enabled(
            if: managedHTTPAppTestsEnabled || (httpAppTestsEnabled && CloudReferenceFixture.enabled)
        )
    )
    func `keeps persisted data across app restart and replacement deployment`() async throws {
        @Sendable func checkRecord(_ app: HTTPAppFixture, _ cli: WendyE2ESession) async throws {
            let first = try await app.response(cli)
            let bytes = try await app.writeFreshRecord(cli, process: first)
            try await app.stop(cli, expectedVersion: nil)
            try await app.start(cli)
            let restarted = try await app.response(cli)
            try #require(restarted.version == first.version && restarted.instance != first.instance)
            try await app.requireRecord(cli, process: restarted, bytes: bytes)

            try await app.setVersion(cli, "2.0.0")
            try await app.deploy(cli, expectedVersion: "2.0.0")
            let updated = try await app.response(cli, expectedVersion: "2.0.0")
            try #require(
                updated.version == "2.0.0" && updated.instance != first.instance
                    && updated.instance != restarted.instance
            )
            try await app.requireRecord(cli, process: updated, bytes: bytes)
        }
        if managedHTTPAppTestsEnabled {
            try await HTTPAppFixture.runDirect { cli, _ in
                try await HTTPAppFixture.withPersistedDeployment(cli) {
                    try await checkRecord($0, cli)
                }
            }
        } else {
            try await HTTPAppFixture.withPersistedApp { app, cli, _, _ in
                try await checkRecord(app, cli)
            }
        }
    }

    /**
     Editing one Compose service under a detached watcher replaces its HTTP
     process. Its sibling keeps its running task, and both services continue
     answering after Ctrl-C stops the watcher.
     */
    @Test(.enabled(if: managedHTTPAppTestsEnabled))
    func `watches one Compose service change and leaves its sibling running`() async throws {
        struct Service: Decodable {
            let pid: Int
            let http: HTTPAppFixture.Response
        }
        struct Pair: Decodable {
            let web: Service
            let sibling: Service
        }
        struct Journey: Decodable {
            let before, updated, afterInterrupt: Pair
        }
        try await HTTPAppFixture.runDirect { cli, _ in
            try await HTTPAppFixture.withProject(
                cli: cli, imageMayBeImported: false, mode: .prebuiltCompose
            ) { app in
                let driver = HTTPAppFixture.supportDirectory.appendingPathComponent("watch_compose.py").path
                let sibling = try await HTTPAppFixture.allocateManagedPort(cli, excluding: app.port)
                let watch = "\(app.command) run --watch --detach --prefix \(app.app) --skip-cloud-registration --no-restart"
                let result = try await cli.sh(
                    "python3 -I \(HTTPAppFixture.quote(driver)) \(app.app) \(app.port) \(sibling) \(watch)"
                ) { result in
                    try result.requireSuccess()
                    return try JSONDecoder().decode(Journey.self, from: Data(result.stdout.utf8))
                }
                let first = result.before, updated = result.updated, last = result.afterInterrupt
                for stage in [first, updated, last] {
                    for service in [stage.web, stage.sibling] {
                        try #require(service.http.app == app.app && UUID(uuidString: service.http.instance) != nil)
                        try #require(service.pid > 0 && service.http.requests > 0)
                    }
                    #expect(stage.web.pid != stage.sibling.pid)
                    #expect(stage.web.http.instance != stage.sibling.http.instance)
                    #expect(stage.sibling.http.version == "sibling-v1")
                    #expect(stage.sibling.pid == first.sibling.pid)
                    #expect(stage.sibling.http.instance == first.sibling.http.instance)
                }
                #expect(first.web.http.version == "1.0.0")
                #expect(updated.web.http.version == "2.0.0")
                #expect(updated.web.http.instance != first.web.http.instance)
                #expect(updated.web.pid != first.web.pid)
                #expect(updated.sibling.http.requests > first.sibling.http.requests)
                #expect(last.web.pid == updated.web.pid)
                #expect(last.web.http.version == updated.web.http.version)
                #expect(last.web.http.instance == updated.web.http.instance)
                #expect(last.web.http.requests > updated.web.http.requests)
                #expect(last.sibling.http.requests > updated.sibling.http.requests)
            }
        }
    }

    /**
     Redeploying a changed prebuilt Compose service applies its changed runtime
     environment: HTTP reports the new payload version from a new process.
     Exactly one entry remains for that app; an unrelated owned app retains its
     inventory, payload version and process while continuing to serve requests.
     This checks the served version; the known companion inventory-version
     defect has a separate opt-in spec.
     */
    @Test(.enabled(if: directHTTPAppTestsEnabled))
    func `redeploys changed HTTP content without replacing an unrelated app`() async throws {
        try await HTTPAppFixture.runDirect { cli, _ in
            try await HTTPAppFixture.withComposeApp(cli: cli) { other in
                try await HTTPAppFixture.withComposeApp(cli: cli) { app in
                    let before = try await app.response(cli)
                    let otherBefore = try await other.response(cli)
                    let inventory = try await app.inventory(cli)
                    try await app.setVersion(cli, "2.0.0")
                    try await app.deploy(cli, expectedVersion: "2.0.0")
                    let after = try await app.response(
                        cli,
                        retryStartup: false,
                        expectedVersion: "2.0.0"
                    )
                    #expect(after.instance != before.instance)
                    try await app.requireState(cli, "RUNNING", expectedVersion: nil)
                    let otherAfter = try await other.response(cli, retryStartup: false)
                    #expect(otherAfter.instance == otherBefore.instance)
                    #expect(otherAfter.requests > otherBefore.requests)
                    #expect(
                        try await app.inventory(cli).filter { $0.name != app.app }
                            == inventory.filter { $0.name != app.app }
                    )
                }
            }
        }
    }

    /**
     A replacement with a locally invalid manifest fails with the original
     configuration diagnostic, before deployment. The last working app keeps
     its inventory and process and continues serving requests. Repairing the
     manifest permits a later changed version to deploy successfully.

     This is preflight preservation, not a promise of rollback after an image
     has been accepted or a replacement has started and then crashed.
     */
    @Test(.enabled(if: directHTTPAppTestsEnabled))
    func `preserves the working HTTP app after invalid replacement configuration`() async throws {
        try await HTTPAppFixture.runDirect { cli, _ in
            try await HTTPAppFixture.withComposeApp(cli: cli) { app in
                let before = try await app.response(cli)
                let inventory = try await app.inventory(cli)
                let path = app.app + "/wendy.json"
                let original = try await LocalCLIAssertions.read(cli, path: path)
                var config = try #require(
                    JSONSerialization.jsonObject(with: Data(original.utf8)) as? [String: Any]
                )
                config["entitlements"] = [["type": "persist", "name": "data", "path": "relative"]]
                let invalid = try JSONSerialization.data(
                    withJSONObject: config,
                    options: [.sortedKeys]
                )
                try await LocalCLIAssertions.write(
                    cli,
                    path: path,
                    text: String(decoding: invalid, as: UTF8.self)
                )
                try await cli.sh(
                    "\(app.command) run --prefix \(app.app) --skip-cloud-registration --detach --no-restart"
                ) { result in
                    #expect(result.status.isFailure)
                    #expect(result.stdout.isEmpty)
                    let lastLine = try #require(result.stderr.split(separator: "\n").last)
                    let envelope = try #require(
                        JSONSerialization.jsonObject(with: Data(lastLine.utf8)) as? [String: Any]
                    )
                    let error = try #require(envelope["error"] as? [String: Any])
                    let message = try #require(error["message"] as? String)
                    #expect(message.contains("companion wendy.json"))
                    #expect(message.contains("persist path must be absolute"))
                    #expect(message.contains("relative"))
                    // global-flags.md permits uncategorized `error`; the
                    // analytics taxonomy is not a per-path JSON-code promise.
                    #expect(!(try #require(error["code"] as? String)).isEmpty)
                    #expect(error["exit"] as? Int == 1)
                    #expect(error["retryable"] as? Bool == false)
                    #expect(error["next_steps"] as? [String] != nil)
                }
                #expect(try await app.inventory(cli) == inventory)
                let survived = try await app.response(cli, retryStartup: false)
                #expect(survived.instance == before.instance)
                #expect(survived.requests > before.requests)
                try await LocalCLIAssertions.write(cli, path: path, text: original)
                try await app.setVersion(cli, "2.0.0")
                try await app.deploy(cli, expectedVersion: "2.0.0")
                let repaired = try await app.response(
                    cli,
                    retryStartup: false,
                    expectedVersion: "2.0.0"
                )
                #expect(repaired.instance != before.instance)
            }
        }
    }

    /**
     A single prebuilt Compose service deploys and starts without a local
     builder. Detached JSON reports unchecked readiness and a usable HTTP
     endpoint. The endpoint belongs to this app, matches the top-level URL,
     and serves the requested app and version.

     The fixture pins a small public Python image by digest and removes its
     exact app afterward, retaining the shared public image cache.
     */
    @Test(.enabled(if: directHTTPAppTestsEnabled))
    func `deploys a prebuilt HTTP service without a local builder`() async throws {
        try await HTTPAppFixture.runDirect { cli, _ in
            try await HTTPAppFixture.withComposeApp(cli: cli) { app in
                // Companion-version preservation has a separate disabled defect spec.
                try await app.requireState(cli, "RUNNING", expectedVersion: nil)
            }
        }
    }

    /**
     An explicitly selected remote builder without BuildKit fails with a
     diagnostic naming that dependency. It does not fall back to a local
     builder, announce a started app, or change existing deployed app state.

     Currently deferred: the supported LAN-only setting exempts build-host
     resolution, so this fixture cannot safely execute the remote-builder path.
     */
    @Test(
        .disabled(
            "Deferred: supported no-Cloud-fallback setting exempts build-host resolution; LAN-only harness cannot contain this remote-builder path"
        )
    )
    func `reports unavailable remote builder without creating an app`() async throws {
        try await HTTPAppFixture.scenario().run { cli, _ in
            try await HTTPAppFixture.withProject(cli: cli, imageMayBeImported: false) { app in
                try await cli.sh(
                    "\(app.command) run --prefix \(app.app) \(app.buildHostArgument) --skip-cloud-registration --detach"
                ) { result in
                    #expect(result.status.isFailure)
                    #expect(result.stdout.isEmpty)
                    #expect(result.stderr.contains("BuildKit"))
                    #expect(result.stderr.contains(app.device))
                }
                let after = try await app.inventory(cli)
                #expect(!after.contains { $0.name == app.app })
            }
        }
    }

    /**
     Remote builds currently reject `--wait-ready` before building or deploying.
     The command returns a failed readiness result and a diagnostic identifying
     the incompatible flags, leaving existing deployed app state untouched.
     Currently deferred with remote-builder cases until the harness can safely
     contain every build-host resolution path without Cloud access.
     */
    @Test(
        .disabled(
            "Deferred with remote-builder cases: build-host resolution is exempt from supported no-Cloud-fallback setting"
        )
    )
    func `rejects unsupported remote readiness before changing deployed apps`() async throws {
        try await HTTPAppFixture.scenario().run { cli, _ in
            try await HTTPAppFixture.withProject(cli: cli, imageMayBeImported: false) { app in
                try await cli.sh(
                    "\(app.command) run --prefix \(app.app) \(app.buildHostArgument) --skip-cloud-registration --detach --wait-ready"
                ) { result in
                    #expect(result.status.isFailure)
                    #expect(result.stderr.contains("--wait-ready"))
                    #expect(result.stderr.contains("--build-host"))
                    let output = try JSONDecoder().decode(
                        HTTPAppFixture.ReadinessFailure.self,
                        from: Data(result.stdout.utf8)
                    )
                    #expect(output.status == "failed")
                    #expect(output.readiness == "not_checked")
                }
                let after = try await app.inventory(cli)
                #expect(!after.contains { $0.name == app.app })
            }
        }
    }

    /**
     An invalid manifest fails before connecting to the explicitly selected
     target or starting a build. A recognized source tree does not bypass
     capability validation or mutate project files on failure.
     */
    @Test
    func `rejects invalid project configuration before contacting a target`() async throws {
        try await scenario.run(authenticated: false) { cli, _ in
            try await LocalCLIAssertions.prepare(cli)
            try await LocalCLIAssertions.write(
                cli,
                path: "wendy.json",
                text:
                    #"{"appId":"first-app","entitlements":[{"type":"persist","name":"data","path":"relative"}]}"#
            )
            try await LocalCLIAssertions.write(cli, path: "Dockerfile", text: "FROM scratch\n")
            let before = try await FirstAppFixture.snapshot(cli)
            let result = try await LocalCLIAssertions.run(
                cli,
                ["run", "--json", "--device", "127.0.0.1:1"],
                exit: 1,
                monitorNetwork: true
            )
            try LocalCLIAssertions.error(
                result,
                code: "config_invalid",
                exit: 1,
                message: "persist path must be absolute"
            )
            try await cli.sh(
                posix: "rm cli-exit network-observation.json",
                power: "Remove-Item -LiteralPath 'cli-exit', 'network-observation.json'"
            )
            #expect(try await FirstAppFixture.snapshot(cli) == before)
        }
    }

    /**
     Displays usage for `wendy run`. The output includes the command synopsis,
     local flags, inherited global flags, and concise descriptions. Help exits
     successfully, writes to stdout, emits no stderr, and leaves configuration,
     cache, project, cloud, and device state untouched.
     */
    @Test
    func `prints command help`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await cli.sh("wendy run --help") { result in
                let stdout = result.stdout
                #expect(result.status.isSuccess)
                #expect(stdout.contains("Reads wendy.json"))
                #expect(stdout.contains("wendy run [flags]"))
                #expect(stdout.contains("--deploy"))
                #expect(stdout.contains("--detach"))
                #expect(stdout.contains("--user-args"))
                #expect(stdout.contains("--prefix"))
                #expect(stdout.contains("--device"))
                #expect(stdout.contains("--build-host"))
                #expect(stdout.contains("--json"))
                #expect(result.stderr == "")
            }
        }
    }

    /**
     Initializes the Python simple-api template, validates and deploys it with
     the local Docker builder, then changes the response in app.py and redeploys.
     The managed Linux Agent serves the edited source at the reported endpoint.
     An unrelated running app keeps its original process and response.
     */
    @Test(.enabled(if: SourceBuildFixture.enabled))
    func `builds, deploys, and starts the current project`() async throws {
        let fixture = SourceBuildFixture()
        let scenario = CLIAndAgentScenario(
            before: { cli, agent in try await fixture.prepare(cli, agent: agent) },
            after: { cli, _ in try await fixture.cleanUp(cli) }
        )
        try await scenario.run(authenticated: false) { cli, _ in
            try await fixture.exercise(cli)
        }
    }

    /**
     A source-only edit to the Stagefile tutorial app rebuilds the app layer
     natively and serves the new message with the original dependency layers.
     Changing the recipe environment requires the image builder again.
     */
    @Test(.enabled(if: SourceBuildFixture.nativeDockerRoot != nil))
    func `redeploys a source edit using the warm Stagefile app layer`() async throws {
        let fixture = SourceBuildFixture(project: .stagefileTutorial)
        try await fixture.nativeLayerScenario().run(authenticated: false) { cli, _ in
            try await fixture.exerciseNativeLayers(cli, contract: .deployedRuntime)
        }
    }

    /**
     A source edit replaces the packaged and running app while reusing the
     dependency layers. Editing the Stagefile environment invalidates that cache.
     */
    @Test(.enabled(if: SourceBuildFixture.nativeDockerRoot != nil))
    func `reuses dependency layers for source edits and rebuilds after a Stagefile edit`()
        async throws
    {
        let fixture = SourceBuildFixture(project: .stagefileTutorial)
        try await fixture.nativeLayerScenario().run(authenticated: false) { cli, _ in
            try await fixture.exerciseNativeLayers(cli, contract: .layerReuse)
        }
    }

    /**
     Editing the tutorial’s HTTP message and redeploying replaces the running app.
     A warm deployment reuses its dependency layers and leaves the peer serving.
     */
    @Test(.enabled(if: SourceBuildFixture.nativeDockerRoot != nil))
    func `serves the edited Stagefile tutorial from a warm source redeployment`() async throws {
        let fixture = SourceBuildFixture(project: .stagefileTutorial)
        try await fixture.nativeLayerScenario().run(authenticated: false) { cli, _ in
            try await fixture.exerciseTutorialSourceEdit(cli)
        }
    }

    /**
     A failing Dockerfile step reports the build error while the installed release
     keeps serving. Repairing the input replaces that app and leaves its peer running.
     */
    @Test(.enabled(if: SourceBuildFixture.nativeDockerRoot != nil))
    func `preserves the serving app after a Dockerfile build fails and deploys the repaired release`()
        async throws
    {
        let fixture = SourceBuildFixture(project: .dockerfileRecovery)
        let scenario = try fixture.managedBuildScenario()
        try await scenario.run(authenticated: false) { cli, _ in
            try await fixture.exerciseBuildRecovery(cli)
        }
    }

    /**
     A detached `--keep-going` run starts the independent API when the backend build
     fails. Wendy skips the dependent worker. Repairing the backend input and
     running the same command starts the complete group while its peer keeps serving.
     */
    @Test(.enabled(if: SourceBuildFixture.nativeDockerRoot != nil))
    func `deploys healthy services with keep-going and completes the group after a build repair`()
        async throws
    {
        let fixture = SourceBuildFixture(project: .serviceRecovery)
        let scenario = try fixture.managedBuildScenario()
        try await scenario.run(authenticated: false) { cli, _ in
            try await fixture.exerciseServiceRecovery(cli)
        }
    }

    /**
     `--deploy` creates or updates the container on the target device and
     leaves it stopped. The command exits successfully after deployment and
     prints no live log stream.
     */
    @Test(
        .disabled(
            "WDY-1950: stopped deployment state needs a disposable managed agent with observable container lifecycle and cleanup."
        )
    )
    func `deploys without starting when requested`() async throws {
        // TODO: enable with the managed-deploy fixture (WDY-1950).
    }

    /**
     `--detach` starts the application and returns after start-up status is
     known. Output includes the app name and how to view logs later.
     */
    @Test(
        .disabled(
            "WDY-1950: detach success and follow-up log guidance need an isolated built app and disposable managed-agent target."
        )
    )
    func `detaches after starting when requested`() async throws {
        // TODO: enable with isolated build and managed-deploy fixtures (WDY-1950).
    }

    /**
     `--detach --wait-ready` reports readiness only after the declared probe
     passes. The selected device serves an actual HTTP response identifying
     this deployment, and inventory names the same app, version, and HTTP port.

     Requires `WENDY_E2E_HTTP_APP=true` and an explicit device. The image builds
     on that same device, so the CLI host needs no container runtime.
     */
    @Test(
        .disabled(
            "CLI rejects --wait-ready with --build-host; this Mac has no local container runtime"
        )
    )
    func `'--wait-ready' confirms a responding HTTP app on the selected device`() async throws {
        try await HTTPAppFixture.scenario().run { cli, _ in
            try await HTTPAppFixture.withApp(cli: cli, waitReady: true) { app in
                _ = try await app.response(cli)
                try await app.requireState(cli, "RUNNING")
            }
        }
    }

    /**
     `--detach` without `--wait-ready` acknowledges start and reports
     `readiness: "not_checked"`. A configured endpoint is useful connection
     information, not a readiness verdict; the caller verifies HTTP separately.
     */
    @Test(
        .enabled(if: httpAppTestsEnabled),
        .disabled(
            "Fixture blocked: Jetson build host has no BuildKit and the CLI host has no container builder; validate a supported builder path before enabling"
        )
    )
    func `'--detach' reports unchecked readiness and a usable HTTP endpoint`() async throws {
        try await HTTPAppFixture.scenario().run { cli, _ in
            try await HTTPAppFixture.withApp(cli: cli, waitReady: false) { app in
                _ = try await app.response(cli)
                try await app.requireState(cli, "RUNNING")
            }
        }
    }

    /**
     `--user-args` preserves argument boundaries and forwards the provided
     values to the started application without interpreting secrets or shell
     metacharacters locally.
     */
    @Test(
        .disabled(
            "WDY-1950: user-argument boundary verification needs a fixture app that reports received argv from a disposable managed target."
        )
    )
    func `passes user arguments to the container`() async throws {
        // TODO: enable with an argv-reporting app fixture (WDY-1950).
    }

    /**
     `--prefix` selects the project directory and `--device` selects the target
     device and skips the picker. The command does not read unrelated
     `wendy.json` files or open interactive device selection.
     */
    @Test(
        .disabled(
            "WDY-1950: explicit prefix/device success needs isolated projects and a disposable managed target without physical device selection."
        )
    )
    func `uses explicit project and device selection`() async throws {
        // TODO: enable with isolated project and managed-target fixtures (WDY-1950).
    }

    /**
     Build failures, invalid project configuration, unreachable devices, or
     deployment errors return a failure status. Partial remote resources are
     either cleaned up or identified clearly for manual cleanup.
     */
    @Test(
        .disabled(
            "WDY-1950: build/deploy failure cleanup needs controllable builder and managed-agent failure modes with observable remote resources."
        )
    )
    func `reports build or deployment failure without claiming success`() async throws {
        // TODO: enable with isolated build/deploy failure fixtures (WDY-1950).
    }

    /**
     With `--json`, emits structured build, deploy, start, and app metadata.
     Progress and streamed container logs do not corrupt stdout JSON.
     */
    @Test(
        .disabled(
            "WDY-1909: 'wendy run' does not implement a complete global --json result; WDY-1950 tracks the isolated deployment fixture needed to verify log separation."
        )
    )
    func `prints JSON run metadata for automation`() async throws {
        // TODO: enable when run JSON and managed-deploy fixtures exist (WDY-1909, WDY-1950).
    }

    /**
     An app whose camera entitlement states `format` and `stamp` reads a camera
     node that carries that format (`pixels`, `native`, or `h264`) with that
     stamp (`time` or `frame`).
     */
    @Test(
        .disabled(
            "DEVICE: a camera node per format and stamp needs a WendyOS device with a camera attached; no host-only fixture."
        )
    )
    func `gives a camera app the node that 'format' and 'stamp' state`() async throws {
        // TODO: enable with a device-bound camera fixture.
    }

    /**
     An app whose camera entitlement states `size` reads pictures scaled down
     to exactly that size, and one that states `preset` with format `h264` has
     the camera's software encoder run at that preset.
     */
    @Test(
        .disabled(
            "DEVICE: camera node size and encoder preset need a WendyOS device with a camera attached; no host-only fixture."
        )
    )
    func `scales and encodes the camera node as 'size' and 'preset' state`() async throws {
        // TODO: enable with a device-bound camera fixture.
    }

    /**
     Validates local run options before selecting or contacting a target device.

     Invalid option combinations fail without discovery, build, deployment, or
     device state changes.
     */
    @Test
    func `validates local options before selecting a device`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await cli.sh("wendy run --prefix missing-project") { result in
                #expect(result.status.isFailure)
                #expect(result.stdout == "")
                #expect(result.stderr.contains("resolving working directory"))
                #expect(result.stderr.contains("does not exist"))
            }
            try await cli.sh("wendy run --chunking nonsense") { result in
                #expect(result.status.isFailure)
                #expect(result.stdout == "")
                #expect(result.stderr.contains("invalid --chunking value"))
                #expect(result.stderr.contains("auto, force, or off"))
            }
            try await cli.sh("wendy run --build-host spark-office --builder buildkit") {
                result in
                #expect(result.status.isFailure)
                #expect(result.stdout == "")
                #expect(result.stderr.contains("--builder selects a local image builder"))
                #expect(result.stderr.contains("cannot be combined with --build-host"))
            }
        }
    }

    /**
     Reports a missing device target before starting a project build.

     Non-interactive failure leaves build artifacts, deployments, and device state
     unchanged.
     */
    @Test
    func `reports missing target before building`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await cli.sh("wendy run") { result in
                #expect(result.status.isFailure)
                #expect(result.stdout == "")
                #expect(result.stderr.contains("no device specified"))
                #expect(result.stderr.contains("--device"))
            }
        }
    }

    /**
     Rejects flags that are not part of the command's documented interface.

     The command reports a usage error on stderr and does not perform the
     requested operation.
     */
    @Test
    func `rejects unknown flags`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await cli.sh("wendy run --bogus") { result in
                #expect(result.status.isFailure)
                #expect(result.stdout == "")
                #expect(result.stderr.contains("unknown flag"))
                #expect(result.stderr.contains("--bogus"))
            }
        }
    }

    /**
     Rejects ordinary stray positional arguments while preserving space-separated
     device values for --hil/--build-host and application arguments after --.

     The command reports a usage error instead of treating undocumented input as
     a valid request.
     */
    @Test
    func `rejects undocumented positional arguments`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await LocalCLIAssertions.prepare(cli)
            let result = try await LocalCLIAssertions.run(
                cli,
                ["run", "unexpected", "--json", "--device", "127.0.0.1:1"],
                exit: 2,
                monitorNetwork: true
            )
            try LocalCLIAssertions.error(result, code: "cli_usage", exit: 2, message: "unexpected")
            try await LocalCLIAssertions.unchanged(cli)

            // Both optional flags still accept a space-separated DEVICE. Stop at
            // a distinct local lifecycle check, before any device/build action.
            for flags in [
                ["--hil", "127.0.0.1:1"], ["--build-host", "127.0.0.1:1", "--hil=127.0.0.1:1"],
            ] {
                let accepted = try await LocalCLIAssertions.run(
                    cli,
                    ["run"] + flags + ["--detach", "--json"],
                    exit: 1
                )
                try LocalCLIAssertions.error(
                    accepted,
                    code: "error",
                    exit: 1,
                    message: "HIL requires an attached, single-app run"
                )
                try await LocalCLIAssertions.unchanged(cli)
            }
            // Application arguments after -- pass parsing and reach RunE's
            // independent environment validation without contacting a target.
            let accepted = try await LocalCLIAssertions.run(
                cli,
                ["run", "--env", "INVALID", "--json", "--", "app-argument", "--app-flag"],
                exit: 2
            )
            try LocalCLIAssertions.error(
                accepted,
                code: "cli_usage",
                exit: 2,
                message: "must be KEY=VALUE"
            )
            try await LocalCLIAssertions.unchanged(cli)
        }
    }
}
