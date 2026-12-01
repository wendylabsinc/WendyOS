import Foundation
import Testing
import WendyE2ETesting

actor MCPJourneyFixture {
    private let fixture: HTTPAppFixture
    private let companionWheels: String?
    private let peer: HTTPAppFixture?
    private var projects: [HTTPAppFixture] { [fixture] + (peer.map { [$0] } ?? []) }
    private var initialInventory: [HTTPAppFixture.App]?

    init(withPeer: Bool = false, companionWheels: String? = nil) throws {
        self.companionWheels = companionWheels
        if companionWheels != nil {
            self.fixture = try HTTPAppFixture(
                device: HTTPAppFixture.managedSelector, mode: .sourceBuild,
                managedPort: Int.random(in: 30_000...49_999), allowKeylessInventoryWarning: true
            )
            self.peer = try HTTPAppFixture(
                device: HTTPAppFixture.managedSelector, mode: .sourceBuild,
                managedPort: 8091, allowKeylessInventoryWarning: true
            )
            return
        }
        let target = try HTTPAppFixture(device: "127.0.0.1", mode: .sourceBuild)
        self.fixture = target
        if withPeer {
            var candidate: HTTPAppFixture
            repeat {
                candidate = try HTTPAppFixture(device: target.device, mode: .sourceBuild)
            } while candidate.port == target.port
            self.peer = candidate
        } else {
            self.peer = nil
        }
    }

    static var managedLoopback: Bool {
        guard let run = WendyE2EEnvironment.runDirectory,
            let device = WendyE2EEnvironment.deviceAddress,
            device.hasPrefix("127.0.0.1:"), UInt16(device.dropFirst("127.0.0.1:".count)) != nil
        else { return false }
        return WendyE2EMachine.cli.isLocal && WendyE2EMachine.agent.isLocal
            && WendyE2EMachineOS.current == .linux
            && FileManager.default.fileExists(atPath: run + "/managed-agent/pid")
    }

    static var runtimeEnabled: Bool {
        managedLoopback && ProcessInfo.processInfo.environment["WENDY_E2E_SOURCE_BUILD"] == "true"
    }

    static func requireManagedListener(_ cli: WendyE2ESession, device: String) async throws {
        let run = try #require(WendyE2EEnvironment.runDirectory)
        let port = try #require(UInt16(device.split(separator: ":").last ?? ""))
        try await cli.sh(
            """
            set -eu
            pid=$(cat \(LocalCLIAssertions.quote(run + "/managed-agent/pid")))
            test "$(cat "/proc/$pid/comm")" = wendy-agent
            ss -Hltpn 'sport = :\(port)' | grep -F "pid=$pid,"
            """
        )
    }

    static func exchange(
        _ cli: WendyE2ESession,
        _ body: String,
        arguments: [String]
    ) async throws -> [String: Any] {
        let support = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
            .deletingLastPathComponent().deletingLastPathComponent().appendingPathComponent(
                "Support"
            )
        let script = """
            import json, sys
            sys.path.insert(0, sys.argv.pop(1))
            from mcp_stdio import session
            """ + "\n" + body
        let args = ([script, support.path] + arguments).map(LocalCLIAssertions.quote)
        let result = try await cli.sh("python3 -I -B -c " + args.joined(separator: " ")) { $0 }
        try #require(result.status.isSuccess, "\(result.readableStderr)")
        return try FirstAppFixture.object(result.stdout)
    }

    private static func prepareValidProject(_ cli: WendyE2ESession) async throws -> String {
        let app = "e2e-mcp-" + UUID().uuidString.lowercased()
        try await cli.sh(
            """
            set -eu
            mkdir valid
            printf '%s' '{"appId":"\(app)","version":"1.0.0","platform":"linux"}' > valid/wendy.json
            printf '%s\\n' 'FROM scratch' > valid/Dockerfile
            """
        )
        return app
    }

    static func validatePlatform(_ cli: WendyE2ESession, device: String) async throws {
        try await requireManagedListener(cli, device: device)
        let app = try await prepareValidProject(cli)
        let valid = try await exchange(
            cli,
            """
            with session() as call:
                call('device_connect', {'device': sys.argv[1]})
                valid = call('project_validate', {'project_path': 'valid'})
                call('device_disconnect')
            print(json.dumps(valid))
            """,
            arguments: [device]
        )
        #expect(valid["app_id"] as? String == app)
        #expect(valid["valid"] as? Bool == true, "\(valid)")
    }

    static func validate(_ cli: WendyE2ESession, device: String) async throws {
        try await requireManagedListener(cli, device: device)
        let app = try await prepareValidProject(cli)
        let cwd = try #require(cli.workingDirectory)
        try await cli.sh(
            """
            set -eu
            cp -R valid invalid
            printf '%s\\n' 'NOT_AN_INSTRUCTION image' > invalid/Dockerfile
            """
        )
        // Independent CLI observation of the Agent selected by the harness.
        let observed = try await FirstAppFixture.run(
            cli,
            ["--json", "--device", device, "device", "info"]
        )
        try observed.requireSuccess()
        let expected = try FirstAppFixture.object(observed.stdout)
        let replies = try await exchange(
            cli,
            """
            device = sys.argv[1]
            with session() as call:
                results = dict(initial=call('wendy_status'),
                               connect=call('device_connect', {'device': device}),
                               active=call('wendy_status'), info=call('device_info'),
                               valid=call('project_validate', {'project_path': 'valid', 'check_device': False}),
                               invalid=call('project_validate', {'project_path': 'invalid', 'check_device': False}),
                               disconnect=call('device_disconnect'), final=call('wendy_status'),
                               after=call('device_info', error='NOT_CONNECTED'))
            print(json.dumps(results))
            """,
            arguments: [device]
        )
        for key in ["initial", "active", "final"] {
            let status = try #require(replies[key] as? [String: Any])
            #expect(status["auth"] as? String == "logged_out")
            #expect(status["connected"] as? Bool == (key == "active"))
            let target = status["command_target"] as? [String: String]
            #expect(target?["device"] == (key == "active" ? device : nil))
        }
        #expect(replies["connect"] as? String == "connected to \(device)")
        #expect(replies["disconnect"] as? String == "disconnected")
        let info = try #require(replies["info"] as? [String: Any])
        for (key, cliKey) in [
            ("version", "version"), ("os", "os"), ("cpu_architecture", "cpuArchitecture"),
        ] {
            let value = try #require(expected[cliKey] as? String)
            try #require(!value.isEmpty)
            #expect(info[key] as? String == value)
        }
        let valid = try #require(replies["valid"] as? [String: Any])
        #expect(valid["valid"] as? Bool == true, "\(valid)")
        #expect(valid["app_id"] as? String == app)
        #expect(valid["build_type"] as? String == "docker")
        let compatibility = try #require(valid["compatibility"] as? [String: Any])
        #expect(compatibility["status"] as? String == "unknown")
        let builds = try #require(valid["builds"] as? [[String: String]])
        #expect(builds == [["type": "docker", "file": cwd + "/valid/Dockerfile"]])
        let invalid = try #require(replies["invalid"] as? [String: Any])
        #expect(invalid["valid"] as? Bool == false)
        let diagnostics = try #require(invalid["diagnostics"] as? [[String: String]])
        #expect(
            diagnostics.contains { row in
                row["severity"] == "error" && row["field"] == "build"
                    && row["message"]?.uppercased().contains("NOT_AN_INSTRUCTION") == true
            }
        )
    }
}

extension MCPJourneyFixture {
    func prepare(_ cli: WendyE2ESession, device: String) async throws {
        // The HTTP fixture uses the Agent's default port for app cleanup.
        try #require(device == "127.0.0.1:50051" && !WendyE2EEnvironment.parallel)
        try await Self.requireManagedListener(cli, device: device)
        for key in [
            "WENDY_AGENT_SOCKET", "DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_CONFIG", "BUILDX_CONFIG",
        ] {
            try #require(
                (ProcessInfo.processInfo.environment[key] ?? "").isEmpty,
                "Unset \(key) in the isolated guest"
            )
        }
        let before = try await fixture.inventory(cli)
        for project in projects {
            try #require(!before.contains { $0.name == project.app || $0.httpPort == project.port })
            try await Self.runtimeResources(cli, project, clean: false)
        }
        // after also runs when before fails. Only clean resources whose names we checked.
        initialInventory = before
        for project in projects {
            if let companionWheels, project.app == peer?.app {
                _ = try await Self.exchange(
                    cli, "from mcp_companion import prepare\nprepare(*sys.argv[1:])\nprint('{}')",
                    arguments: [project.app, companionWheels]
                )
            } else {
                try await project.prepare(cli)
            }
        }
    }

    func cleanUp(_ cli: WendyE2ESession) async throws {
        guard let before = initialInventory else { return }
        var errors: [String] = []
        for project in projects {
            do {
                if try await project.inventory(cli).contains(where: { $0.name == project.app }) {
                    try await cli.sh(
                        "\(project.command) device apps remove \(project.app) --force --cleanup"
                    )
                }
            } catch { errors.append("Removing \(project.app) failed: \(error)") }
            do {
                try await Self.runtimeResources(cli, project, clean: true)
            } catch {
                errors.append(
                    "Cleaning up the builder and images for \(project.app) failed: \(error)"
                )
            }
        }
        do {
            let after = try await fixture.inventory(cli)
            #expect(after.sorted { $0.name < $1.name } == before.sorted { $0.name < $1.name })
        } catch { errors.append("Final inventory after \(fixture.app) failed: \(error)") }
        try #require(errors.isEmpty, "\(errors.joined(separator: "\n"))")
    }

    // Each test calls scenario.run directly so its recorder and native interval use the test's name.
    nonisolated var scenario: CLIAndAgentScenario {
        CLIAndAgentScenario(
            before: { cli, agent in try await self.prepare(cli, device: agent.machine.address) },
            after: { cli, _ in try await self.cleanUp(cli) }
        )
    }

    nonisolated func discoverAppTools(_ cli: WendyE2ESession, device: String) async throws {
        let companion = try #require(peer)
        let directory = try #require(cli.recorder?.testDirectoryPath)
        let observed = try await FirstAppFixture.run(cli, ["--json", "--device", device, "device", "info"])
        try observed.requireSuccess()
        let expected = try FirstAppFixture.object(observed.stdout)
        let replies = try await Self.exchange(
            cli, "from mcp_companion import journey\nprint(json.dumps(journey(*sys.argv[1:])))",
            arguments: [device, fixture.app, String(fixture.port), companion.app, directory + "/app-tools.jsonl"]
        )
        for connection in ["first", "second"] {
            let info = try #require(replies[connection] as? [String: Any])
            for (key, cliKey) in [("version", "version"), ("os", "os"), ("cpu_architecture", "cpuArchitecture")] {
                let value = try #require(expected[cliKey] as? String)
                try #require(!value.isEmpty)
                #expect(info[key] as? String == value)
            }
        }
        let nonce = try #require(replies["nonce"] as? String)
        for phase in ["direct", "disconnected", "after"] {
            let state = try #require(replies[phase] as? [String: Any])
            #expect(state["message"] as? String == nonce)
        }
        let peers = try #require(replies["peers"] as? [[String: Any]])
        #expect(peers.count == 4 && peers.allSatisfy { $0["app"] as? String == fixture.app })
    }

    nonisolated func diagnose(_ cli: WendyE2ESession, device: String) async throws {
        let app = fixture.app
        let (replies, _) = try await observeRunningApp(
            cli,
            device: device,
            observation: """
                def observe(call, app):
                    inventory = call('container_list')['containers']
                    success = call('container_exec', {'app_name': app, 'command': ['printenv', 'WENDY_APP_ID']})
                    failure = call('container_exec', {'app_name': app, 'command': ['sh', '-c',
                        'printf "%s-out" "$WENDY_APP_ID"; printf "%s-err" "$WENDY_APP_ID" >&2; exit 7']},
                        error='COMMAND_FAILED')
                    inspect = call('app_inspect', {'app_name': app, 'project_path': app,
                                                   'fields': ['state', 'readiness']})
                    missing = call('app_inspect', {'app_name': app + '-absent'}, error='NOT_FOUND')
                    return dict(inventory=inventory, success=success, failure=failure, inspect=inspect, missing=missing)
                """
        )
        let rows = try #require(replies["inventory"] as? [[String: Any]])
        let matches = rows.filter { $0["app_name"] as? String == app }
        try #require(matches.count == 1)
        #expect(
            matches[0]["app_version"] as? String == "1.0.0"
                && matches[0]["running_state"] as? String == "RUNNING"
        )
        for (key, code, stdout, stderr) in [
            ("success", 0, app + "\n", ""), ("failure", 7, app + "-out", app + "-err"),
        ] {
            let exec = try #require(replies[key] as? [String: Any])
            #expect(exec["exit_code"] as? Int == code && exec["truncated"] as? Bool == false)
            #expect(exec["stdout"] as? String == stdout)
            #expect(exec["stderr"] as? String == stderr)
        }
        let inspected = try #require(replies["inspect"] as? [String: Any])
        #expect(inspected["app_name"] as? String == app)
        let state = try #require(inspected["state"] as? [String: Any])
        #expect(state["running_state"] as? String == "RUNNING")
        let readiness = try #require(inspected["readiness"] as? [String: Any])
        #expect(readiness["status"] as? String == "passed")
        let checks = try #require(readiness["checks"] as? [[String: Any]])
        try #require(checks.count == 1)
        #expect(
            checks[0]["kind"] as? String == "tcp_socket"
                && checks[0]["port"] as? Int == fixture.port
        )
        #expect(checks[0]["status"] as? String == "passed")
    }

    nonisolated func recover(_ cli: WendyE2ESession, device: String) async throws {
        let peer = try #require(self.peer)
        let (replies, _) = try await observeRunningApp(
            cli,
            device: device,
            observation: """
                from mcp_app_recovery import diagnose_and_recover
                def observe(call, app):
                    return diagnose_and_recover(call, app, \(fixture.port), '\(peer.app)', \(peer.port))
                """
        )
        let original = try #require(replies["payload"] as? [String: Any])
        let targetInstances = try #require(replies["target_instances"] as? [String])
        #expect(targetInstances.first == original["instance"] as? String)
        #expect(targetInstances.count == 3 && Set(targetInstances).count == 3)
        let peerRequests = try #require(replies["peer_requests"] as? [Int])
        #expect(
            peerRequests.count == 5 && zip(peerRequests, peerRequests.dropFirst()).allSatisfy(<)
        )
    }

    nonisolated func collectLogs(_ cli: WendyE2ESession, device: String) async throws {
        let app = fixture.app
        let (replies, marker) = try await observeRunningApp(
            cli,
            device: device,
            observation: """
                def observe(call, app):
                    query = {'app_name': app, 'service_name': app}
                    all_logs = call('telemetry_logs', query)['logs']
                    logs = call('telemetry_logs', {**query, 'min_severity': 17})
                    return dict(all_logs=all_logs, logs=logs['logs'])
                """
        )
        let logs = try #require(replies["logs"] as? [[String: Any]])
        let unfiltered = try #require(replies["all_logs"] as? [[String: Any]])
        #expect(
            unfiltered.contains {
                $0["body"] as? String == "INFO e2e stdout " + marker + "\n"
                    && $0["severityText"] as? String == "INFO"
                    && ($0["attributes"] as? [String: String])?["stream"] == "stdout"
                    && ($0["resource"] as? [String: Any])?["service.name"] as? String == app
            }
        )
        #expect(
            logs.contains {
                $0["body"] as? String == "ERROR e2e stderr " + marker + "\n"
                    && ($0["attributes"] as? [String: String])?["stream"] == "stderr"
            }
        )
        for row in logs {
            let resource = try #require(row["resource"] as? [String: Any])
            #expect(resource["service.name"] as? String == app)
            let severity = try #require(row["severityText"] as? String)
            #expect(severity.hasPrefix("ERROR") || severity.hasPrefix("FATAL"))
            #expect((row["body"] as? String)?.contains("INFO e2e stdout " + marker) == false)
        }
    }

    private nonisolated func observeRunningApp(
        _ cli: WendyE2ESession,
        device: String,
        observation: String
    ) async throws -> (replies: [String: Any], marker: String) {
        let app = fixture.app
        let replies = try await Self.exchange(
            cli,
            observation + "\n" + """
                import http.client, urllib.parse
                device, app, port = sys.argv[1:]
                with session(builder=app) as call:
                    call('device_connect', {'device': device})
                    target = call('wendy_status')
                    if target['command_target']['device'] != device or target['auth'] != 'logged_out':
                        raise ValueError(f'unexpected deployment target: {target}')
                    run = call('run', {'project_path': app, 'wait_ready': True, 'timeout_seconds': 240,
                                       'readiness_timeout_seconds': 30}, timeout=260)
                    url = urllib.parse.urlsplit(run['url'])
                    if url.scheme != 'http' or url.port != int(port) or run['app'] != app:
                        raise ValueError(f'unexpected readiness receipt: {run}')
                    # Only dial the local guest. Verify the receipt also names a guest address.
                    import subprocess
                    interfaces = json.loads(subprocess.check_output(['ip', '-j', 'address', 'show']))
                    if url.hostname not in {a['local'] for i in interfaces for a in i['addr_info']}:
                        raise ValueError(f'endpoint outside the selected guest: {url}')
                    http = http.client.HTTPConnection(url.hostname, url.port, timeout=3)
                    try:
                        http.request('GET', '/ready')
                        response = http.getresponse()
                        if response.status != 200:
                            raise ValueError(f'readiness HTTP status: {response.status}')
                        payload = json.load(response)
                    finally:
                        http.close()
                    observations = observe(call, app)
                    call('device_disconnect')
                print(json.dumps(dict(run=run, payload=payload, **observations)))
                """,
            arguments: [device, app, String(fixture.port)]
        )
        let receipt = try #require(replies["run"] as? [String: Any])
        #expect(
            receipt["status"] as? String == "ready" && receipt["readiness"] as? String == "passed"
        )
        let payload = try #require(replies["payload"] as? [String: Any])
        #expect(payload["app"] as? String == app && payload["version"] as? String == "1.0.0")
        let instance = try #require(payload["instance"] as? String)
        try #require(UUID(uuidString: instance) != nil)
        let request = try #require(payload["requests"] as? Int)
        try #require(request > 0)
        return (replies, "app=\(app) instance=\(instance) version=1.0.0 request=\(request)")
    }

    private static func runtimeResources(
        _ cli: WendyE2ESession,
        _ fixture: HTTPAppFixture,
        clean: Bool
    ) async throws {
        // The Docker builder and both runtime stores can retain names even if run fails before start.
        let result = try await FirstAppFixture.python(
            cli,
            """
            import socket, subprocess, sys
            app, port, clean = sys.argv[1:]
            def lines(*command):
                return subprocess.check_output(command, text=True).splitlines()
            errors = []
            for listing, removal, matches in [
                (['docker','buildx','ls','--format','{{.Name}}'], ['docker','buildx','rm'],
                 lambda ref: ref in (app, app + '-oci', app + '-mtls')),
                (['docker','image','ls','--format','{{.Repository}}:{{.Tag}}'], ['docker','image','rm'],
                 lambda ref: ref.rsplit('/', 1)[-1] == app + ':latest'),
                (['ctr','-n','default','images','ls','-q'], ['ctr','-n','default','images','rm'],
                 lambda ref: ref.rsplit('/', 1)[-1] == app + ':latest'),
            ]:
                try:
                    if clean == 'true':
                        for ref in filter(matches, lines(*listing)):
                            if subprocess.run([*removal, ref]).returncode:
                                errors.append(f'could not remove {ref}')
                    if any(map(matches, lines(*listing))):
                        errors.append(f'{app} still present in {listing}')
                except subprocess.CalledProcessError as error:
                    errors.append(str(error))
            if errors:
                sys.exit('; '.join(errors))
            assert app not in lines('ctr', '-n', 'default', 'containers', 'ls', '-q')
            with socket.socket() as sock:
                sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
                sock.bind(('0.0.0.0', int(port)))
            """,
            arguments: [fixture.app, String(fixture.port), String(clean)]
        )
        try #require(result.status.isSuccess, "\(result.readableStderr)")
    }
}
