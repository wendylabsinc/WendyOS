import Foundation
import Testing
import WendyE2ETesting

/// Direct CLI participants are compared with the standard cached ROS CLI daemon.
@Suite struct ROS2CLIObserverComparisonTests {
    @Test(
        .enabled(if: ProcessInfo.processInfo.environment["WENDY_E2E_ROS2_CLI_COMPARISON"] == "true")
    )
    func `compares direct CLI snapshots with the cached graph daemon`() async throws {
        let fixture = ROS2Fixture(deviceBus: true)
        let app = fixture.app
        let scenario = CLIAndAgentScenario(
            before: { try await fixture.prepare($0, agent: $1) },
            after: { cli, _ in try await fixture.cleanUp(cli) }
        )
        try await scenario.run(authenticated: false) { cli, _ in
            try await fixture.deploy(cli)
            try await fixture.requireNodes(cli)
            let initialGraph = try await fixture.observeGraph(cli, departed: false)
            let inspection = ROS2ServiceInspection(cli: cli, app: app, deviceBus: true)
            #if os(Linux)
                let peer = app + "-observer"
                let initial = try await inspection.command(
                    ROS2ServiceInspection.ctr + ["tasks", "ls"]
                )
                let pid = try ROS2ServiceProcesses.runningPID(peer, in: initial)
                let original = try MediaEpisodeFixture.identity(pid)
                let environment = try ROS2ServiceInspection.ddsEnvironment(
                    Data(contentsOf: URL(fileURLWithPath: "/proc/\(pid)/environ"))
                )
                let keys = [
                    "ROS_DOMAIN_ID", "ROS_LOCALHOST_ONLY", "RMW_IMPLEMENTATION", "CYCLONEDDS_URI",
                ]
                let variables = keys.compactMap { key in environment[key].map { key + "=" + $0 } }
                var observations: [[String: Any]] = []
                func cliNodes(
                    spinTime: String
                ) async throws -> (nodes: [String], duration: String) {
                    let result = try await cli.run(
                        executable: "/usr/bin/env",
                        arguments: ROS2ServiceInspection.ctr + [
                            "tasks", "exec", "--exec-id",
                            "node-list-" + UUID().uuidString.lowercased(),
                            peer, "/usr/bin/env",
                        ] + variables + [
                            "/bin/bash", "-c",
                            "source /opt/ros/humble/setup.bash && exec ros2 node list "
                                + "--no-daemon --spin-time \(spinTime) --all",
                        ],
                        timeoutSeconds: 10,
                        requireUTF8: true
                    )
                    try result.requireSuccess()
                    return (
                        result.stdout.split(whereSeparator: \.isNewline).map(String.init),
                        String(describing: result.duration)
                    )
                }
                func snapshot(_ phase: String, spinTime: String) async throws {
                    let (nodes, duration) = try await cliNodes(spinTime: spinTime)
                    let direct = nodes.filter {
                        $0.hasPrefix("/_ros2cli_") && !$0.contains("daemon")
                    }
                    try #require(
                        direct.count == 1,
                        "Direct CLI must identify its short-lived participant"
                    )
                    try #require(
                        nodes.contains(initialGraph.daemon),
                        "Direct invocation must leave the same cached daemon visible"
                    )
                    let after = try await inspection.command(
                        ROS2ServiceInspection.ctr + ["tasks", "ls"]
                    )
                    try #require(try ROS2ServiceProcesses.runningPID(peer, in: after) == pid)
                    try #require(try MediaEpisodeFixture.identity(pid) == original)
                    observations.append([
                        "phase": phase, "spinTime": spinTime, "nodes": nodes, "direct": direct,
                        "ddsEnvironment": environment.filter { keys.contains($0.key) },
                        "seesCachedDaemon": nodes.contains(initialGraph.daemon),
                        "seesTalker": nodes.contains("/talker"),
                        "seesListener": nodes.contains("/listener"),
                        "daemonPID": pid, "daemonBirth": original.birth,
                        "commandDuration": duration,
                    ])
                }
                try await snapshot("present-0.5", spinTime: "0.5")
                try await snapshot("present-2", spinTime: "2")

                let daemon = initialGraph.daemon
                try await fixture.remove(cli)
                let departedGraph = try await fixture.observeGraph(cli, departed: true)
                try #require(departedGraph.daemon == daemon)
                try #require(!departedGraph.nodes.contains("/talker"))
                try #require(!departedGraph.nodes.contains("/listener"))
                try await snapshot("departed-0.5", spinTime: "0.5")
                try await snapshot("departed-2", spinTime: "2")
                let direct = observations.compactMap { ($0["direct"] as? [String])?.first }
                try #require(
                    Set(direct).count == 4,
                    "Each direct invocation creates a distinct observer"
                )
                let output = try #require(cli.recorder?.testDirectoryPath)
                try JSONSerialization.data(
                    withJSONObject: observations,
                    options: [.prettyPrinted, .sortedKeys]
                ).write(
                    to: URL(fileURLWithPath: output).appendingPathComponent(
                        "node-list-comparison.json"
                    ),
                    options: .withoutOverwriting
                )
            #else
                throw CocoaError(.featureUnsupported)
            #endif
        }
    }
}
