import Foundation
import WendyE2ETesting

extension ROS2HostRuntime {
    static func checkSidecar(_ labels: [String: String], app: String) throws {
        guard
            [app + "_talker", app + "_listener"].contains(labels["sh.wendy/ros2.anchor.id"] ?? ""),
            labels["sh.wendy/ros2.rmw"] == "rmw_cyclonedds_cpp"
        else { throw ROS2ServiceProcesses.Invalid("Incorrect ROS sidecar owner") }
    }

    #if os(Linux)
        func observeGraph(
            departed: Bool,
            state: ROS2CLIObserverState?,
            recorder: String?
        ) async throws -> (state: ROS2CLIObserverState, graph: ROS2DaemonGraph) {
            let observer = app + "-observer"
            let initial: ROS2CLIObserverState
            if let state {
                initial = state
            } else {
                guard !departed else {
                    throw ROS2ServiceProcesses.Invalid(
                        "Cannot observe departure before graph setup"
                    )
                }
                let source = try await inspection.service("talker")
                let keys = [
                    "ROS_DOMAIN_ID", "RMW_IMPLEMENTATION", "ROS_LOCALHOST_ONLY", "CYCLONEDDS_URI",
                ]
                let ddsEnvironment = source.environment.filter { keys.contains($0.key) }
                let variables = [
                    "ROS_DOMAIN_ID", "RMW_IMPLEMENTATION", "ROS_LOCALHOST_ONLY", "CYCLONEDDS_URI",
                ].compactMap { key in source.environment[key].map { key + "=" + $0 } }
                _ = try await inspection.command(
                    ROS2ServiceInspection.ctr + [
                        "run", "-d", "--null-io", "--label", "e2e.observer=" + app,
                        "--with-ns", "network:/proc/\(source.pid)/ns/net",
                        "--with-ns", "ipc:/proc/\(source.pid)/ns/ipc",
                        source.image, observer, "/usr/bin/env",
                    ] + variables + ["/bin/bash", "-c", "exec sleep infinity"]
                )
                let identity = try await observerIdentity(observer)
                initial = ROS2CLIObserverState(
                    pid: identity.pid,
                    birth: UInt64(identity.birth),
                    environment: ddsEnvironment,
                    daemon: nil
                )
            }

            let started = ProcessInfo.processInfo.systemUptime
            var window = initial.daemon.map {
                ROS2GraphWindow(daemon: $0, departed: departed, start: started)
            }
            while ProcessInfo.processInfo.systemUptime - started < 35 {
                let identity = try await observerIdentity(observer)
                guard identity.pid == initial.pid, UInt64(identity.birth) == initial.birth else {
                    throw ROS2ServiceProcesses.Invalid("ROS CLI observer task changed")
                }
                let variables = [
                    "ROS_DOMAIN_ID", "RMW_IMPLEMENTATION", "ROS_LOCALHOST_ONLY", "CYCLONEDDS_URI",
                ].compactMap { key in initial.environment[key].map { key + "=" + $0 } }
                let result = try await inspection.cli.run(
                    executable: "/usr/bin/env",
                    arguments: ROS2ServiceInspection.ctr + [
                        "tasks", "exec", "--exec-id", "node-list-" + UUID().uuidString.lowercased(),
                        observer, "/usr/bin/env",
                    ] + variables + [
                        "/bin/bash", "-c",
                        "source /opt/ros/humble/setup.bash && exec ros2 node list --all",
                    ],
                    timeoutSeconds: 10,
                    requireUTF8: true
                )
                try result.requireSuccess()
                let graph = try ROS2DaemonGraph.parse(result.stdout)
                if let daemon = initial.daemon ?? window?.daemon {
                    guard graph.daemon == daemon else {
                        throw ROS2ServiceProcesses.Invalid("The cached ROS CLI daemon was replaced")
                    }
                }
                let nextState = ROS2CLIObserverState(
                    pid: initial.pid,
                    birth: initial.birth,
                    environment: initial.environment,
                    daemon: initial.daemon ?? graph.daemon
                )
                if window == nil {
                    window = ROS2GraphWindow(
                        daemon: graph.daemon,
                        departed: departed,
                        start: started
                    )
                }
                let sample = ROS2GraphSample(
                    stamp: ProcessInfo.processInfo.systemUptime,
                    nodes: graph.nodes
                )
                guard var currentWindow = window else {
                    throw ROS2ServiceProcesses.Invalid("Missing ROS CLI graph window")
                }
                let accepted = currentWindow.accepts(
                    sample,
                    at: ProcessInfo.processInfo.systemUptime
                )
                window = currentWindow
                if accepted {
                    if let recorder {
                        let file = departed ? "departed-graph.json" : "present-graph.json"
                        let bytes = try JSONSerialization.data(
                            withJSONObject: [sample.stamp, sample.nodes],
                            options: [.sortedKeys]
                        )
                        try bytes.write(
                            to: URL(fileURLWithPath: recorder).appendingPathComponent(file),
                            options: .withoutOverwriting
                        )
                    }
                    print("ROS CLI daemon \(graph.daemon), nodes \(graph.nodes)")
                    return (nextState, graph)
                }
                try await Task.sleep(for: .milliseconds(200))
            }
            throw ROS2ServiceProcesses.Invalid(
                departed
                    ? "ROS CLI daemon did not observe continuous departure"
                    : "ROS CLI daemon did not observe both live peers"
            )
        }

        private func observerIdentity(
            _ name: String
        ) async throws -> MediaEpisodeFixture.ProcessIdentity {
            let info = try await inspection.document(["containers", "info", name])
            let labels = try Self.labels(info)
            guard labels["e2e.observer"] == app else {
                throw ROS2ServiceProcesses.Invalid("Foreign ROS CLI observer")
            }
            let table = try await inspection.command(ROS2ServiceInspection.ctr + ["tasks", "ls"])
            let pid = try ROS2ServiceProcesses.runningPID(name, in: table)
            return try MediaEpisodeFixture.identity(pid)
        }
    #endif
}
