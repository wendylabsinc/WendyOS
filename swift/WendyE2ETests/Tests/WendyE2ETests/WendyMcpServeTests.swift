import Foundation
import Testing
import WendyE2ETesting

@Suite
struct `'wendy mcp serve'` {
    let scenario = CLIAndAgentScenario()

    /**
     Displays stdio server usage and flags without starting the protocol loop.
     */
    @Test
    func `prints command help`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await cli.sh("wendy mcp serve --help") { result in
                let stdout = result.stdout
                #expect(result.status.isSuccess)
                #expect(stdout.contains("Model Context Protocol server"))
                #expect(stdout.contains("Usage:"))
                #expect(stdout.contains("wendy mcp serve [flags]"))
                #expect(stdout.contains("--device"))
                #expect(stdout.contains("--help"))
                #expect(stdout.contains("--json"))
                #expect(result.stderr == "")
            }
        }
    }

    /**
     Negotiates an MCP session over newline-delimited stdio and lists Wendy's
     core tools without mixing diagnostics into protocol stdout. Specialist
     groups such as `cloud` stay unlisted until `wendy_tools` enables them.
     */
    @Test
    func `serves MCP tools over stdio`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await cli.sh(
                posix: """
                    printf '%s\n' \
                      '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"swift-e2e","version":"1"}}}' \
                      '{"jsonrpc":"2.0","method":"notifications/initialized","params":{}}' \
                      '{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}' \
                    | wendy mcp serve
                    """,
                power: """
                    @(
                      '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"swift-e2e","version":"1"}}}',
                      '{"jsonrpc":"2.0","method":"notifications/initialized","params":{}}',
                      '{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}'
                    ) | wendy mcp serve
                    exit $LASTEXITCODE
                    """
            ) { result in
                #expect(result.status.isSuccess)
                #expect(result.stderr == "")

                let responses = try mcpResponsesByID(result.normalizedStdout, expectedIDs: [1, 2])
                let initialize = try #require(responses[1])
                #expect(initialize["jsonrpc"] as? String == "2.0")
                #expect(initialize["id"] as? Int == 1)
                let initializeResult = try #require(initialize["result"] as? [String: Any])
                #expect(initializeResult["protocolVersion"] as? String == "2024-11-05")
                let serverInfo = try #require(initializeResult["serverInfo"] as? [String: Any])
                #expect(serverInfo["name"] as? String == "wendy")

                let toolsResponse = try #require(responses[2])
                #expect(toolsResponse["id"] as? Int == 2)
                let toolsResult = try #require(toolsResponse["result"] as? [String: Any])
                let tools = try #require(toolsResult["tools"] as? [[String: Any]])
                let names = Set(tools.compactMap { $0["name"] as? String })
                #expect(names.count == tools.count)
                #expect(tools.count == 16)
                #expect(names.contains("wendy_status"))
                #expect(names.contains("wendy_tools"))
                #expect(names.contains("auth_login"))
                #expect(names.contains("device_connect"))
                #expect(!names.contains("cloud_connect"))
            }
        }
    }

    #if os(Linux) || os(macOS)
        /**
         Connects a signed-out MCP client to the managed Linux Agent, reads its identity,
         and validates its project's build inputs with device checks disabled. Invalid instructions
         identify the faulty input. Disconnecting clears the target for subsequent calls.
         */
        @Test(.enabled(if: MCPAppFixture.managedLoopback))
        func `validates a project on a signed-out loopback connection`() async throws {
            try await self.scenario.run(authenticated: false, isolation: .perTest) { cli, agent in
                let device = agent.machine.address
                try await MCPAppFixture.requireManagedListener(cli, device: device)
                let app = try await MCPAppFixture.prepareValidProject(cli)
                let cwd = try #require(cli.workingDirectory)
                try await cli.sh(
                    "cp -R valid invalid && printf '%s\\n' 'NOT_AN_INSTRUCTION image' > invalid/Dockerfile"
                )
                let expected = try await MCPAppFixture.identity(cli, device: device)
                try await withMCP(cli) { mcp, _ in
                    func checkStatus(device expectedDevice: String?) async throws {
                        let status = try await mcp.object("wendy_status")
                        #expect(status["auth"] as? String == "logged_out")
                        #expect(MCPClient.boolean(status["connected"]) == (expectedDevice != nil))
                        let target = status["command_target"] as? [String: Any]
                        #expect(target?["device"] as? String == expectedDevice)
                    }
                    try await checkStatus(device: nil)
                    let connected = try await mcp.text("device_connect", ["device": device])
                    #expect(connected == "connected to \(device)")
                    try await checkStatus(device: device)
                    let info = try await mcp.object("device_info")
                    for key in ["version", "os", "cpu_architecture"] {
                        let value = try #require(expected[key])
                        try #require(!value.isEmpty)
                        #expect(info[key] as? String == value)
                    }
                    let valid = try await mcp.object(
                        "project_validate",
                        ["project_path": "valid", "check_device": false]
                    )
                    #expect(MCPClient.boolean(valid["valid"]) == true, "\(valid)")
                    #expect(valid["app_id"] as? String == app)
                    #expect(valid["build_type"] as? String == "docker")
                    let compatibility = try #require(valid["compatibility"] as? [String: Any])
                    #expect(compatibility["status"] as? String == "unknown")
                    let builds = try #require(valid["builds"] as? [[String: String]])
                    #expect(builds == [["type": "docker", "file": cwd + "/valid/Dockerfile"]])
                    let invalid = try await mcp.object(
                        "project_validate",
                        ["project_path": "invalid", "check_device": false]
                    )
                    #expect(MCPClient.boolean(invalid["valid"]) == false)
                    let diagnostics = try #require(invalid["diagnostics"] as? [[String: String]])
                    #expect(
                        diagnostics.contains { row in
                            row["severity"] == "error" && row["field"] == "build"
                                && row["message"]?.uppercased().contains("NOT_AN_INSTRUCTION")
                                    == true
                        }
                    )
                    let disconnected = try await mcp.text("device_disconnect")
                    #expect(disconnected == "disconnected")
                    try await checkStatus(device: nil)
                    _ = try await mcp.object("device_info", error: "NOT_CONNECTED")
                }
            }
        }

        /**
         A Linux Dockerfile project is compatible with a connected Ubuntu Linux Agent
         of the same architecture when project validation checks the device. The
         current validator rejects Ubuntu's distribution ID. Set
         `WENDY_E2E_KNOWN_MCP_DEFECTS=1` to replay the failing expectation.

         Tracked by [WDY-4442 — MCP project_validate rejects Linux projects on Ubuntu Agents](https://linear.app/wendylabsinc/issue/WDY-4442/mcp-project-validate-rejects-linux-projects-on-ubuntu-agents).
         */
        @Test(
            .enabled(if: MCPAppFixture.managedLoopback),
            .disabled(
                if: ProcessInfo.processInfo.environment["WENDY_E2E_KNOWN_MCP_DEFECTS"] != "1",
                "WDY-4442: project_validate rejects Linux projects on Ubuntu Agents. Replay with WENDY_E2E_KNOWN_MCP_DEFECTS=1."
            )
        )
        func `accepts a Linux project on the connected Linux Agent`() async throws {
            try await self.scenario.run(authenticated: false, isolation: .perTest) { cli, agent in
                let device = agent.machine.address
                try await MCPAppFixture.requireManagedListener(cli, device: device)
                let app = try await MCPAppFixture.prepareValidProject(cli)
                try await withMCP(cli) { mcp, _ in
                    _ = try await mcp.text("device_connect", ["device": device])
                    let valid = try await mcp.object("project_validate", ["project_path": "valid"])
                    #expect(valid["app_id"] as? String == app)
                    #expect(MCPClient.boolean(valid["valid"]) == true, "\(valid)")
                    _ = try await mcp.text("device_disconnect")
                }
            }
        }

        /**
         Deploys an HTTP app through MCP, fetches its ready response, then diagnoses that
         same running container. Exec preserves separate streams and the command exit
         code. Inspection probes the project's declared port and identifies an absent app.
         */
        @Test(.enabled(if: MCPAppFixture.runtimeEnabled))
        func `deploys and diagnoses a running app over MCP`() async throws {
            let fixture = try MCPAppFixture()
            try await fixture.scenario.run(authenticated: false, isolation: .perTest) {
                cli,
                agent in
                let target = fixture.fixture
                let app = target.app
                let device = agent.machine.address
                try await withMCP(cli, builder: app) { mcp, _ in
                    try await mcp.connect(device)
                    let run = try await mcp.object("run", target.deploymentArguments, timeout: 260)
                    let ready = try await MCPAppFixture.ready(cli, app: target, receipt: run)
                    #expect(ready.app == app)
                    let inventory = try await mcp.object("container_list")
                    let success = try await mcp.object(
                        "container_exec",
                        ["app_name": app, "command": ["printenv", "WENDY_APP_ID"]]
                    )
                    let failure = try await mcp.object(
                        "container_exec",
                        [
                            "app_name": app,
                            "command": [
                                "sh", "-c",
                                #"printf "%s-out" "$WENDY_APP_ID"; printf "%s-err" "$WENDY_APP_ID" >&2; exit 7"#,
                            ],
                        ],
                        error: "COMMAND_FAILED"
                    )
                    let inspected = try await mcp.object(
                        "app_inspect",
                        ["app_name": app, "project_path": app, "fields": ["state", "readiness"]]
                    )
                    _ = try await mcp.object(
                        "app_inspect",
                        ["app_name": app + "-absent"],
                        error: "NOT_FOUND"
                    )
                    let rows = try #require(inventory["containers"] as? [[String: Any]])
                    let matches = rows.filter { $0["app_name"] as? String == app }
                    try #require(matches.count == 1)
                    #expect(
                        matches[0]["app_version"] as? String == "1.0.0"
                            && matches[0]["running_state"] as? String == "RUNNING"
                    )
                    for (key, code, stdout, stderr) in [
                        ("success", 0, app + "\n", ""), ("failure", 7, app + "-out", app + "-err"),
                    ] {
                        let exec = key == "success" ? success : failure
                        #expect(
                            MCPClient.integer(exec["exit_code"]) == code
                                && MCPClient.boolean(exec["truncated"]) == false
                        )
                        #expect(exec["stdout"] as? String == stdout)
                        #expect(exec["stderr"] as? String == stderr)
                    }
                    #expect(inspected["app_name"] as? String == app)
                    let state = try #require(inspected["state"] as? [String: Any])
                    #expect(state["running_state"] as? String == "RUNNING")
                    let readiness = try #require(inspected["readiness"] as? [String: Any])
                    #expect(readiness["status"] as? String == "passed")
                    let checks = try #require(readiness["checks"] as? [[String: Any]])
                    try #require(checks.count == 1)
                    #expect(
                        checks[0]["kind"] as? String == "tcp_socket"
                            && checks[0]["port"] as? Int == target.port
                    )
                    #expect(checks[0]["status"] as? String == "passed")
                    _ = try await mcp.text("device_disconnect")
                }
            }
        }

        /**
         Diagnoses a running app with bounded exec commands. A failed command reports its
         exit status and separate output streams. A timed-out command ends while the app
         stays healthy. Starting the target again replaces its HTTP process. Stopping and
         starting it restores service while a second app keeps serving from the same process.
         */
        @Test(.enabled(if: MCPAppFixture.runtimeEnabled))
        func `diagnoses and recovers one app while its peer stays running`() async throws {
            let fixture = try MCPAppFixture(withPeer: true)
            try await fixture.scenario.run(authenticated: false, isolation: .perTest) {
                cli,
                agent in
                let target = fixture.fixture
                let peer = try #require(fixture.peer)
                let app = target.app
                let device = agent.machine.address
                try await withMCP(cli, builder: app) { mcp, _ in
                    try await mcp.connect(device)
                    let run = try await mcp.object("run", target.deploymentArguments, timeout: 260)
                    let deployed = try await MCPAppFixture.ready(cli, app: target, receipt: run)
                    let peerRun = try await mcp.object(
                        "run",
                        peer.deploymentArguments,
                        timeout: 260
                    )
                    let peerTarget = try #require(peerRun["target"] as? [String: Any])
                    #expect(
                        peerTarget["device"] as? String == device
                            && peerTarget["transport"] as? String == "direct"
                    )
                    let originalPeer = try await MCPAppFixture.ready(
                        cli,
                        app: peer,
                        receipt: peerRun
                    )
                    let original = try await MCPAppFixture.httpResponse(cli, app: target)
                    #expect(original.instance == deployed.instance)
                    var peerRequests = originalPeer.requests
                    func checkPeer() async throws {
                        let current = try await MCPAppFixture.httpResponse(cli, app: peer)
                        #expect(
                            current.instance == originalPeer.instance
                                && current.requests > peerRequests
                        )
                        peerRequests = current.requests
                    }
                    func inventory(_ targetState: String) async throws {
                        let result = try await mcp.object("container_list")
                        let rows = try #require(result["containers"] as? [[String: Any]])
                        for (name, state) in [(app, targetState), (peer.app, "RUNNING")] {
                            let found = rows.filter { $0["app_name"] as? String == name }
                            try #require(found.count == 1)
                            #expect(
                                found[0]["app_version"] as? String == "1.0.0"
                                    && found[0]["running_state"] as? String == state
                            )
                        }
                    }
                    func exec(
                        _ command: [String],
                        options: [String: Any] = [:],
                        error: String? = nil
                    ) async throws -> [String: Any] {
                        var args = options
                        args["app_name"] = app
                        args["command"] = command
                        return try await mcp.object("container_exec", args, error: error)
                    }
                    try await inventory("RUNNING")
                    let path = "/tmp/" + app + ".conf"
                    let failed = try await exec(
                        [
                            "sh", "-c",
                            #"echo "$WENDY_APP_ID"; if test ! -e "$1"; then echo "missing $1" >&2; exit 7; fi"#,
                            "sh", path,
                        ],
                        error: "COMMAND_FAILED"
                    )
                    #expect(
                        MCPClient.integer(failed["exit_code"]) == 7
                            && MCPClient.boolean(failed["truncated"]) == false
                    )
                    #expect(
                        failed["stdout"] as? String == app + "\n"
                            && failed["stderr"] as? String == "missing " + path + "\n"
                    )

                    let diagnostic = [
                        "sh", "-c", #"cat /etc/os-release && echo "app=$WENDY_APP_ID" >&2"#,
                    ]
                    let full = try await exec(diagnostic)
                    #expect(
                        MCPClient.integer(full["exit_code"]) == 0
                            && MCPClient.boolean(full["truncated"]) == false
                    )
                    let stdout = try #require(full["stdout"] as? String)
                    let stderr = try #require(full["stderr"] as? String)
                    #expect(stdout.contains("PRETTY_NAME=") && stderr == "app=\(app)\n")
                    let budget = max(stdout.utf8.count, stderr.utf8.count)
                    let limited = try await exec(diagnostic, options: ["max_bytes": budget])
                    let out = try #require(limited["stdout"] as? String)
                    let err = try #require(limited["stderr"] as? String)
                    #expect(
                        MCPClient.integer(limited["exit_code"]) == 0
                            && MCPClient.boolean(limited["truncated"]) == true
                    )
                    #expect(
                        out.utf8.count + err.utf8.count == budget && stdout.hasPrefix(out)
                            && stderr.hasPrefix(err)
                    )

                    // Record the exact process waiting for a missing config. Its natural wait is 120s.
                    let start = ContinuousClock.now
                    let timed = try await exec(
                        [
                            "sh", "-c",
                            #"""
                            birth=$(awk '{print $22}' /proc/$$/stat) || exit 1
                            echo "$$ $birth"
                            i=0
                            while test ! -e "$1" && test "$i" -lt 120; do sleep 1; i=$((i + 1)); done
                            """#, "sh", path,
                        ],
                        options: ["timeout_seconds": 3],
                        error: "TIMEOUT"
                    )
                    let elapsed = start.duration(to: .now)
                    let (seconds, attoseconds) = elapsed.components
                    try mcp.record(
                        "observe",
                        ["timeout_seconds_observed": Double(seconds) + Double(attoseconds) / 1e18]
                    )
                    #expect(elapsed >= .milliseconds(2500) && elapsed < .seconds(15))
                    #expect(
                        timed["exit_code"] == nil && MCPClient.boolean(timed["truncated"]) == false
                            && timed["stderr"] as? String == ""
                    )
                    let identity = try #require(timed["stdout"] as? String).split(
                        whereSeparator: \.isWhitespace
                    )
                    try #require(identity.count == 2)
                    let pid = try #require(Int(identity[0]))
                    let birth = try #require(Int(identity[1]))
                    try #require(pid > 1 && birth > 0)
                    let gone = try await exec(
                        [
                            "sh", "-c",
                            #"""
                            stat=/proc/$1/stat
                            i=0
                            while test -e "$stat"; do
                                current=$(awk '{print $22}' "$stat") || { test ! -e "$stat" && break; exit 1; }
                                test "$current" = "$2" || break
                                test "$i" -lt 100 || exit 1
                                sleep 0.1; i=$((i + 1))
                            done
                            echo "gone $1 $2"
                            """#, "sh", String(pid), String(birth),
                        ],
                        options: ["timeout_seconds": 15]
                    )
                    #expect(
                        gone["stdout"] as? String == "gone \(pid) \(birth)\n"
                            && MCPClient.integer(gone["exit_code"]) == 0
                    )
                    #expect(start.duration(to: .now) < .seconds(60))
                    let healthy = try await MCPAppFixture.httpResponse(cli, app: target)
                    #expect(healthy.instance == original.instance)
                    try await checkPeer()

                    func restart() async throws -> String {
                        let message = try await mcp.text(
                            "container_start",
                            ["app_name": app, "max_chunks": 1],
                            timeout: 40
                        )
                        let deadline = ContinuousClock.now + .seconds(5)
                        while try !MCPAppFixture.acceptsLoopback(port: target.port) {
                            try #require(
                                ContinuousClock.now < deadline,
                                "App HTTP listener did not return"
                            )
                            try await Task.sleep(for: .milliseconds(100))
                        }
                        let current = try await MCPAppFixture.httpResponse(cli, app: target)
                        try #require(UUID(uuidString: current.instance) != nil)
                        let greeting = "serving \(app) instance=\(current.instance)\n"
                        #expect(
                            !message.isEmpty
                                && (greeting.hasPrefix(message)
                                    || message == "container \(app) started")
                        )
                        try await inventory("RUNNING")
                        try await checkPeer()
                        return current.instance
                    }
                    let second = try await restart()
                    #expect(second != original.instance)
                    let stopped = try await mcp.text(
                        "container_stop",
                        ["app_name": app],
                        timeout: 45
                    )
                    #expect(stopped == "container \(app) stopped")
                    try await inventory("STOPPED")
                    #expect(try !MCPAppFixture.acceptsLoopback(port: target.port))
                    try await checkPeer()
                    let third = try await restart()
                    #expect(Set([original.instance, second, third]).count == 3)
                    _ = try await mcp.text("device_disconnect")
                }
            }
        }

        // Keep the full function name on one line for the scenario recorder.
        // swift-format-ignore
        /**
         Discovers the shipped RobotCompanion's tools on a live stdio session and changes its display
         message. Disconnecting withdraws the tools while the app still serves that message directly.
         Reconnecting restores the descriptors and message. Removing the app withdraws its tools
         and listener while a peer keeps serving from the same process.
         */
        @Test(
            .enabled(
                if: MCPAppFixture.runtimeEnabled
                    && ProcessInfo.processInfo.environment["WENDY_E2E_MCP_COMPANION_WHEELS"] != nil
            )
        )
        func `discovers app tools and preserves their state across a device reconnect until app removal`()
            async throws
        {
            let wheels = try #require(
                ProcessInfo.processInfo.environment["WENDY_E2E_MCP_COMPANION_WHEELS"]
            )
            let fixture = try MCPAppFixture(companionWheels: wheels)
            try await fixture.scenario.run(authenticated: false, isolation: .perTest) {
                cli,
                agent in
                let peer = fixture.fixture
                let companion = try #require(fixture.peer)
                let app = companion.app
                let prefix = app.replacingOccurrences(of: "-", with: "_") + "__"
                let read = prefix + "get_status"
                let write = prefix + "set_message"
                let nonce = "display " + UUID().uuidString.lowercased()
                let device = agent.machine.address
                let identity = try await MCPAppFixture.identity(cli, device: device)
                try await withMCP(cli, builder: peer.app, traceName: "app-tools.jsonl") {
                    mcp,
                    initialized in
                    let capabilities = try #require(initialized["capabilities"] as? [String: Any])
                    try #require(
                        MCPClient.boolean((capabilities["tools"] as? [String: Any])?["listChanged"])
                            == true
                    )
                    try await mcp.connect(device)
                    func verifyDevice() async throws {
                        let info = try await mcp.object("device_info")
                        for (field, value) in identity { #expect(info[field] as? String == value) }
                    }
                    try await verifyDevice()
                    var args = peer.deploymentArguments
                    args["build_type"] = "docker"
                    let run = try await mcp.object("run", args, timeout: 260)
                    let peerTarget = try #require(run["target"] as? [String: Any])
                    #expect(
                        peerTarget["device"] as? String == device
                            && peerTarget["transport"] as? String == "direct"
                    )
                    let original = try await MCPAppFixture.ready(cli, app: peer, receipt: run)
                    var lastRequests = original.requests
                    func recordPeer(_ response: HTTPAppFixture.Response) throws {
                        try mcp.record(
                            "observe",
                            [
                                "peer": [
                                    "app": response.app, "instance": response.instance,
                                    "requests": response.requests,
                                ]
                            ]
                        )
                    }
                    try recordPeer(original)
                    func checkPeer() async throws {
                        let response = try await MCPAppFixture.httpResponse(cli, app: peer)
                        try recordPeer(response)
                        #expect(
                            response.instance == original.instance
                                && response.requests > lastRequests
                        )
                        lastRequests = response.requests
                    }
                    let baseline = try await mcp.catalog(prefix: prefix, present: false)
                    let core = Set(baseline.keys.filter { !$0.contains("__") })
                    let start = try await mcp.watermark()
                    let launched = try await mcp.object(
                        "run",
                        [
                            "project_path": app, "build_type": "docker",
                            "wait_ready": false, "timeout_seconds": 240,
                        ],
                        timeout: 260
                    )
                    try #require(
                        launched["app"] as? String == app
                            && launched["readiness"] as? String == "not_checked"
                    )
                    try #require(
                        ["started", "running"].contains(launched["status"] as? String ?? "")
                    )
                    let target = try #require(launched["target"] as? [String: Any])
                    #expect(
                        target["device"] as? String == device
                            && target["transport"] as? String == "direct"
                    )
                    let catalog = try await mcp.catalog(
                        prefix: prefix,
                        present: true,
                        after: start,
                        core: core
                    )
                    let descriptors = catalog.filter { $0.key.hasPrefix(prefix) }
                    for (name, readOnly) in [(read, true), (write, false)] {
                        let tool = try #require(descriptors[name])
                        let annotations = try #require(tool["annotations"] as? [String: Any])
                        #expect(
                            MCPClient.boolean(annotations["readOnlyHint"]) == readOnly
                                && MCPClient.boolean(annotations["idempotentHint"]) == true
                        )
                        let schema = try #require(tool["inputSchema"] as? [String: Any])
                        #expect(schema["type"] as? String == "object")
                        if readOnly {
                            if let properties = schema["properties"] {
                                #expect((properties as? [String: Any])?.isEmpty == true)
                            }
                            if let required = schema["required"] {
                                #expect((required as? [String])?.isEmpty == true)
                            }
                        } else {
                            #expect(schema["required"] as? [String] == ["text"])
                            let properties = try #require(
                                schema["properties"] as? [String: [String: Any]]
                            )
                            #expect(properties["text"]?["type"] as? String == "string")
                        }
                    }
                    let listener = try await MCPCompanion.listener(cli, app: app)
                    try mcp.record("observe", ["published_task": listener.fields])
                    let initial = try await mcp.appObject(read)
                    let uptime = try #require(initial["uptime_seconds"] as? Double)
                    #expect(MCPClient.boolean(initial["ready"]) == true && uptime >= 0)
                    #expect(initial["message"] as? String == "Ready to talk to ChatGPT.")
                    let changed = try await mcp.appObject(write, ["text": nonce])
                    #expect(changed as NSDictionary == ["message": nonce] as NSDictionary)
                    let direct = try await MCPCompanion.directStatus(cli)
                    try mcp.record("observe", ["direct": direct])
                    #expect(
                        MCPClient.boolean(direct["ready"]) == true
                            && direct["message"] as? String == nonce
                    )
                    try await checkPeer()

                    let beforeDisconnect = try await mcp.watermark()
                    let disconnected = try await mcp.text("device_disconnect")
                    #expect(disconnected == "disconnected")
                    _ = try await mcp.catalog(
                        prefix: prefix,
                        present: false,
                        after: beforeDisconnect,
                        core: core
                    )
                    let stillServing = try await MCPCompanion.directStatus(cli)
                    try mcp.record("observe", ["disconnected": stillServing])
                    #expect(
                        MCPClient.boolean(stillServing["ready"]) == true
                            && stillServing["message"] as? String == nonce
                    )

                    let beforeConnect = try await mcp.watermark()
                    try await mcp.connect(device)
                    try await verifyDevice()
                    let reconnected = try await mcp.catalog(
                        prefix: prefix,
                        present: true,
                        after: beforeConnect,
                        core: core
                    )
                    #expect(
                        reconnected.filter { $0.key.hasPrefix(prefix) } as NSDictionary
                            == descriptors as NSDictionary
                    )
                    let same = try await MCPCompanion.listener(cli, app: app)
                    try mcp.record("observe", ["reconnected_task": same.fields])
                    #expect(same == listener)
                    let after = try await mcp.appObject(read)
                    #expect(
                        after["message"] as? String == nonce
                            && MCPClient.boolean(after["ready"]) == true
                    )
                    #expect(try #require(after["uptime_seconds"] as? Double) >= uptime)
                    try await checkPeer()

                    let beforeDelete = try await mcp.watermark()
                    let deleted = try await mcp.text(
                        "container_delete",
                        ["app_name": app, "delete_image": false, "delete_volumes": false]
                    )
                    #expect(deleted == "container \(app) deleted")
                    _ = try await mcp.catalog(
                        prefix: prefix,
                        present: false,
                        after: beforeDelete,
                        core: core
                    )
                    let stale = try await mcp.request(
                        "tools/call",
                        ["name": read, "arguments": [:]],
                        errorCode: -32602
                    )
                    let reason = try #require(stale["message"] as? String)
                    #expect(reason.contains(read) && reason.contains("not found"))
                    for kind in ["tasks", "containers"] {
                        let names = try await MCPCompanion.output(
                            cli,
                            "ctr",
                            ["-n", "default", kind, "ls", "-q"]
                        )
                        #expect(!names.split(whereSeparator: \.isNewline).contains(Substring(app)))
                    }
                    let sockets = try await MCPCompanion.output(
                        cli,
                        "ss",
                        ["-H", "-ltnp", "sport = :8091"]
                    )
                    #expect(sockets.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
                    let inventory = try await mcp.object("container_list")
                    let rows = try #require(inventory["containers"] as? [[String: Any]])
                    #expect(!rows.contains { $0["app_name"] as? String == app })
                    let peers = rows.filter { $0["app_name"] as? String == peer.app }
                    #expect(
                        peers.compactMap { $0["running_state"] as? String } == ["RUNNING"]
                            && peers.count == 1
                    )
                    try await checkPeer()
                    let final = try await mcp.text("device_disconnect")
                    #expect(final == "disconnected")
                }
            }
        }

        /**
         Collects the running app's request-specific stdout log with the default collection
         limit. Filtering to error severity returns the same request's stderr log and excludes
         its INFO record. This guarantee remains unverified because populated collections
         intermittently time out at the default limit.

         Tracked by [WDY-4443 — MCP log collection intermittently fails at its ten-second limit](https://linear.app/wendylabsinc/issue/WDY-4443/mcp-log-collection-intermittently-fails-at-its-ten-second-limit).
         */
        @Test(
            .enabled(if: MCPAppFixture.runtimeEnabled),
            .disabled(
                if: ProcessInfo.processInfo.environment["WENDY_E2E_KNOWN_MCP_DEFECTS"] != "1",
                "WDY-4443: populated log collection intermittently times out. Replay with WENDY_E2E_KNOWN_MCP_DEFECTS=1."
            )
        )
        func `collects and filters logs from a running app over MCP`() async throws {
            let fixture = try MCPAppFixture()
            try await fixture.scenario.run(authenticated: false, isolation: .perTest) {
                cli,
                agent in
                let target = fixture.fixture
                let app = target.app
                let device = agent.machine.address
                try await withMCP(cli, builder: app) { mcp, _ in
                    try await mcp.connect(device)
                    let run = try await mcp.object("run", target.deploymentArguments, timeout: 260)
                    let ready = try await MCPAppFixture.ready(cli, app: target, receipt: run)
                    let marker =
                        "app=\(app) instance=\(ready.instance) version=1.0.0 request=\(ready.requests)"
                    let all = try await mcp.object(
                        "telemetry_logs",
                        ["app_name": app, "service_name": app]
                    )
                    let filtered = try await mcp.object(
                        "telemetry_logs",
                        ["app_name": app, "service_name": app, "min_severity": 17]
                    )
                    let logs = try #require(filtered["logs"] as? [[String: Any]])
                    let unfiltered = try #require(all["logs"] as? [[String: Any]])
                    #expect(
                        unfiltered.contains {
                            $0["body"] as? String == "INFO e2e stdout " + marker + "\n"
                                && $0["severityText"] as? String == "INFO"
                                && ($0["attributes"] as? [String: String])?["stream"] == "stdout"
                                && ($0["resource"] as? [String: Any])?["service.name"] as? String
                                    == app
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
                        #expect(
                            (row["body"] as? String)?.contains("INFO e2e stdout " + marker) == false
                        )
                    }
                    _ = try await mcp.text("device_disconnect")
                }
            }
        }

    #endif

    /**
     Explicitly enabling the cloud tool group keeps the core tools available
     and advertises cloud connection tools to MCP clients.
     */
    @Test
    func `serves selected cloud MCP tools over stdio`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await cli.sh(
                posix: """
                    printf '%s\n' \
                      '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"swift-e2e","version":"1"}}}' \
                      '{"jsonrpc":"2.0","method":"notifications/initialized","params":{}}' \
                      '{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}' \
                    | wendy mcp serve --tool-groups cloud
                    """,
                power: """
                    @(
                      '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"swift-e2e","version":"1"}}}',
                      '{"jsonrpc":"2.0","method":"notifications/initialized","params":{}}',
                      '{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}'
                    ) | wendy mcp serve --tool-groups cloud
                    exit $LASTEXITCODE
                    """
            ) { result in
                #expect(result.status.isSuccess)
                #expect(result.stderr == "")

                let responses = try mcpResponsesByID(result.normalizedStdout, expectedIDs: [1, 2])
                let toolsResponse = try #require(responses[2])
                #expect(toolsResponse["id"] as? Int == 2)
                let toolsResult = try #require(toolsResponse["result"] as? [String: Any])
                let tools = try #require(toolsResult["tools"] as? [[String: Any]])
                let names = Set(tools.compactMap { $0["name"] as? String })
                #expect(names.contains("wendy_tools"))
                #expect(names.contains("device_connect"))
                #expect(names.contains("cloud_connect"))
            }
        }
    }

    /**
     An initial device failure remains disconnected and is exposed through
     structured MCP state or errors without corrupting protocol stdout.
     */
    @Test(
        .disabled(
            "WDY-1942: --device uses a lazy gRPC connection, records an unreachable target as active, and exposes the failure only as a stderr warning during container scanning rather than structured MCP state."
        )
    )
    func `connects to an initial device when provided`() async throws {
        // TODO: enable with an unreachable loopback endpoint when MCP reports accurate structured connection state (WDY-1942).
    }

    /**
     Handles protocol requests without opening interactive pickers, browser
     windows, or terminal UI.
     */
    @Test
    func `does not prompt while serving`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await cli.sh(
                posix: """
                    printf '%s\n' \
                      '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"swift-e2e","version":"1"}}}' \
                      '{"jsonrpc":"2.0","method":"notifications/initialized","params":{}}' \
                      '{"jsonrpc":"2.0","id":2,"method":"resources/list","params":{}}' \
                    | wendy mcp serve
                    """,
                power: """
                    @(
                      '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"swift-e2e","version":"1"}}}',
                      '{"jsonrpc":"2.0","method":"notifications/initialized","params":{}}',
                      '{"jsonrpc":"2.0","id":2,"method":"resources/list","params":{}}'
                    ) | wendy mcp serve
                    exit $LASTEXITCODE
                    """
            ) { result in
                #expect(result.status.isSuccess)
                #expect(result.stderr == "")
                #expect(!result.stdout.lowercased().contains("select a device"))
                #expect(!result.stdout.lowercased().contains("press enter"))

                let responses = try mcpResponsesByID(result.normalizedStdout, expectedIDs: [1, 2])
                let resourcesResponse = try #require(responses[2])
                #expect(resourcesResponse["id"] as? Int == 2)
                #expect(resourcesResponse["error"] == nil)
                let resourcesResult = try #require(resourcesResponse["result"] as? [String: Any])
                let resources = try #require(resourcesResult["resources"] as? [[String: Any]])
                #expect(resources.contains { $0["uri"] as? String == "wendy://guide" })
            }
        }
    }

    /**
     Closing stdin terminates the server successfully without protocol output
     or a lingering child process.
     */
    @Test
    func `shuts down cleanly when stdin closes`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await cli.sh(
                posix: "wendy mcp serve < /dev/null",
                power: """
                    $null | wendy mcp serve
                    exit $LASTEXITCODE
                    """
            ) { result in
                #expect(result.status.isSuccess)
                #expect(result.stdout == "")
                #expect(result.stderr == "")
            }
        }
    }

    /**
     Unknown flags fail before the stdio protocol loop starts.
     */
    @Test
    func `rejects undocumented flags`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await cli.sh("wendy mcp serve --bogus") { result in
                #expect(result.status.isFailure)
                #expect(result.stdout == "")
                #expect(result.stderr.contains("unknown flag"))
                #expect(result.stderr.contains("--bogus"))
            }
        }
    }

    /**
     Extra positional arguments are rejected instead of being silently
     ignored while the server starts.
     */
    @Test(
        .disabled(
            "WDY-1934: 'wendy mcp serve' silently accepts extra positional arguments because the leaf command has no cobra.NoArgs validator."
        )
    )
    func `rejects undocumented positional arguments`() async throws {
        // TODO: enable when MCP leaf commands reject positional arguments (WDY-1934).
    }

    @Test(arguments: [false, true])
    func `matches stdio responses by request ID`(reversed: Bool) throws {
        let initialize =
            #"{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2024-11-05","serverInfo":{"name":"wendy"}}}"#
        let tools = #"{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"cloud_connect"}]}}"#
        let lines = reversed ? [tools, initialize] : [initialize, tools]
        let responses = try mcpResponsesByID(lines.joined(separator: "\n"), expectedIDs: [1, 2])
        let initializeResult = try #require(responses[1]?["result"] as? [String: Any])
        #expect(initializeResult["protocolVersion"] as? String == "2024-11-05")
        let toolsResult = try #require(responses[2]?["result"] as? [String: Any])
        let listedTools = try #require(toolsResult["tools"] as? [[String: Any]])
        #expect(listedTools.compactMap { $0["name"] as? String } == ["cloud_connect"])
    }
}

// JSON-RPC correlates concurrent responses by ID, not by their arrival order.
// Keep missing, duplicate, unexpected and malformed responses visible as failures.
private func mcpResponsesByID(
    _ stdout: String,
    expectedIDs: Set<Int>
) throws -> [Int: [String: Any]] {
    let lines = stdout.split(separator: "\n")
    try #require(lines.count == expectedIDs.count)
    var responses: [Int: [String: Any]] = [:]
    for line in lines {
        let response = try #require(
            try JSONSerialization.jsonObject(with: Data(line.utf8)) as? [String: Any]
        )
        #expect(response["jsonrpc"] as? String == "2.0")
        #expect(response["error"] == nil)
        let id = try #require(response["id"] as? Int)
        try #require(expectedIDs.contains(id))
        try #require(responses[id] == nil)
        responses[id] = response
    }
    return responses
}
