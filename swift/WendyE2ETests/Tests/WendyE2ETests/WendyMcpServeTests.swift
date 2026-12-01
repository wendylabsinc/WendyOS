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

    /**
     Connects a signed-out MCP client to the managed Linux Agent, reads its identity,
     and validates its project's build inputs with device checks disabled. Invalid instructions
     identify the faulty input. Disconnecting clears the target for subsequent calls.
     */
    @Test(.enabled(if: MCPJourneyFixture.managedLoopback))
    func `validates a project on a signed-out loopback connection`() async throws {
        try await self.scenario.run(authenticated: false, isolation: .perTest) { cli, agent in
            try await MCPJourneyFixture.validate(cli, device: agent.machine.address)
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
        .enabled(if: MCPJourneyFixture.managedLoopback),
        .disabled(
            if: ProcessInfo.processInfo.environment["WENDY_E2E_KNOWN_MCP_DEFECTS"] != "1",
            "WDY-4442: project_validate rejects Linux projects on Ubuntu Agents. Replay with WENDY_E2E_KNOWN_MCP_DEFECTS=1."
        )
    )
    func `accepts a Linux project on the connected Linux Agent`() async throws {
        try await self.scenario.run(authenticated: false, isolation: .perTest) { cli, agent in
            try await MCPJourneyFixture.validatePlatform(cli, device: agent.machine.address)
        }
    }

    /**
     Deploys an HTTP app through MCP, fetches its ready response, then diagnoses that
     same running container. Exec preserves separate streams and the command exit
     code. Inspection probes the project's declared port and identifies an absent app.
     */
    @Test(.enabled(if: MCPJourneyFixture.runtimeEnabled))
    func `deploys and diagnoses a running app over MCP`() async throws {
        let fixture = try MCPJourneyFixture()
        try await fixture.scenario.run(authenticated: false, isolation: .perTest) { cli, agent in
            try await fixture.diagnose(cli, device: agent.machine.address)
        }
    }

    /**
     Diagnoses a running app with bounded exec commands. A failed command reports its
     exit status and separate output streams. A timed-out command ends while the app
     stays healthy. Starting the target again replaces its HTTP process. Stopping and
     starting it restores service while a second app keeps serving from the same process.
     */
    @Test(.enabled(if: MCPJourneyFixture.runtimeEnabled))
    func `diagnoses and recovers one app while its peer stays running`() async throws {
        let fixture = try MCPJourneyFixture(withPeer: true)
        try await fixture.scenario.run(authenticated: false, isolation: .perTest) { cli, agent in
            try await fixture.recover(cli, device: agent.machine.address)
        }
    }

    /**
     Discovers the shipped RobotCompanion's tools on a live stdio session and changes its display
     message. Disconnecting withdraws the tools while the app still serves that message directly.
     Reconnecting restores the descriptors and message. Removing the app withdraws its tools
     and listener while a peer keeps serving from the same process.
     */
    @Test(.enabled(if: MCPJourneyFixture.runtimeEnabled
        && ProcessInfo.processInfo.environment["WENDY_E2E_MCP_COMPANION_WHEELS"] != nil))
    func `discovers app tools and preserves their state across a device reconnect until app removal`() async throws {
        let wheels = try #require(ProcessInfo.processInfo.environment["WENDY_E2E_MCP_COMPANION_WHEELS"])
        let fixture = try MCPJourneyFixture(companionWheels: wheels)
        try await fixture.scenario.run(authenticated: false, isolation: .perTest) { cli, agent in
            try await fixture.discoverAppTools(cli, device: agent.machine.address)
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
        .enabled(if: MCPJourneyFixture.runtimeEnabled),
        .disabled(
            if: ProcessInfo.processInfo.environment["WENDY_E2E_KNOWN_MCP_DEFECTS"] != "1",
            "WDY-4443: populated log collection intermittently times out. Replay with WENDY_E2E_KNOWN_MCP_DEFECTS=1."
        )
    )
    func `collects and filters logs from a running app over MCP`() async throws {
        let fixture = try MCPJourneyFixture()
        try await fixture.scenario.run(authenticated: false, isolation: .perTest) { cli, agent in
            try await fixture.collectLogs(cli, device: agent.machine.address)
        }
    }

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
