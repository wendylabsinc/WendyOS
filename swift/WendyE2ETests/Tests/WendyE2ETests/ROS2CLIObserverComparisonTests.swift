import Foundation
import Testing
import WendyE2ETesting

/// Installed CLI snapshots are compared with the continuing independent participant.
@Suite struct ROS2CLIObserverComparisonTests {
    @Test(
        .enabled(if: ProcessInfo.processInfo.environment["WENDY_E2E_ROS2_CLI_COMPARISON"] == "true")
    )
    func `compares bounded CLI snapshots with the surviving graph observer`() async throws {
        let fixture = ROS2Fixture(deviceBus: true)
        let app = fixture.app
        let scenario = CLIAndAgentScenario(
            before: { try await fixture.prepare($0, agent: $1) },
            after: { cli, _ in try await fixture.cleanUp(cli) }
        )
        try await scenario.run(authenticated: false) { cli, _ in
            try await fixture.deploy(cli)
            try await fixture.requireNodes(cli)
            try await fixture.observeGraph(cli, departed: false)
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
                    noDaemon: Bool,
                    spinTime: String = ""
                ) async throws -> (nodes: [String], duration: String) {
                    let options = noDaemon ? ["--no-daemon", "--spin-time", spinTime] : []
                    let result = try await cli.run(
                        executable: "/usr/bin/env",
                        arguments: ROS2ServiceInspection.ctr + [
                            "tasks", "exec", "--exec-id",
                            "node-list-" + UUID().uuidString.lowercased(),
                            peer, "/usr/bin/env",
                        ] + variables + [
                            "/bin/bash", "-c",
                            "source /opt/ros/humble/setup.bash && exec ros2 node list "
                                + options.joined(separator: " ") + " --all",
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
                    let (nodes, duration) = try await cliNodes(noDaemon: true, spinTime: spinTime)
                    let direct = nodes.filter {
                        $0.hasPrefix("/_ros2cli_") && !$0.contains("daemon")
                    }
                    try #require(
                        direct.count == 1,
                        "Direct CLI must identify its short-lived participant"
                    )
                    let after = try await inspection.command(
                        ROS2ServiceInspection.ctr + ["tasks", "ls"]
                    )
                    try #require(try ROS2ServiceProcesses.runningPID(peer, in: after) == pid)
                    try #require(try MediaEpisodeFixture.identity(pid) == original)
                    observations.append([
                        "phase": phase, "spinTime": spinTime, "nodes": nodes, "direct": direct,
                        "ddsEnvironment": environment.filter { keys.contains($0.key) },
                        "seesPersistentObserver": nodes.contains(
                            "/" + peer.replacingOccurrences(of: "-", with: "_")
                        ),
                        "seesTalker": nodes.contains("/talker"),
                        "seesListener": nodes.contains("/listener"),
                        "observerPID": pid, "observerBirth": original.birth,
                        "commandDuration": duration,
                    ])
                }
                try await snapshot("present-0.5", spinTime: "0.5")
                try await snapshot("present-2", spinTime: "2")

                func waitForDaemonGraph(
                    departed: Bool,
                    expected: String? = nil
                ) async throws -> String {
                    let start = ProcessInfo.processInfo.systemUptime
                    var daemon = expected
                    var window = expected.map {
                        ROS2GraphWindow(observer: $0, departed: departed, start: start)
                    }
                    while ProcessInfo.processInfo.systemUptime - start < 35 {
                        let (nodes, duration) = try await cliNodes(noDaemon: false)
                        let graph = try ROS2DaemonGraph.parse(nodes.joined(separator: "\n"))
                        if let daemon {
                            try #require(
                                graph.daemon == daemon,
                                "The cached ROS daemon was replaced"
                            )
                        } else {
                            daemon = graph.daemon
                            window = ROS2GraphWindow(
                                observer: graph.daemon,
                                departed: departed,
                                start: start
                            )
                        }
                        let sample = ROS2GraphSample(
                            stamp: ProcessInfo.processInfo.systemUptime,
                            nodes: graph.nodes
                        )
                        guard var current = window else {
                            throw ROS2ServiceProcesses.Invalid("Missing ROS daemon graph window")
                        }
                        let now = ProcessInfo.processInfo.systemUptime
                        let accepted = current.accepts(sample, at: now)
                        window = current
                        observations.append([
                            "phase": departed ? "daemon-departed" : "daemon-present",
                            "daemon": graph.daemon, "nodes": graph.nodes, "accepted": accepted,
                            "commandDuration": duration,
                        ])
                        if accepted { return try #require(daemon) }
                        try await Task.sleep(for: .milliseconds(200))
                    }
                    throw ROS2ServiceProcesses.Invalid(
                        departed
                            ? "ROS CLI daemon did not observe continuous departure"
                            : "ROS CLI daemon did not observe both live peers"
                    )
                }
                let daemon = try await waitForDaemonGraph(departed: false)
                try await fixture.remove(cli)
                _ = try await waitForDaemonGraph(departed: true, expected: daemon)
                try await fixture.observeGraph(cli, departed: true)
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
