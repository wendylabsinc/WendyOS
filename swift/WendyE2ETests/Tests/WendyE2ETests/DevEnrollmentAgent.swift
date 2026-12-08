#if os(macOS) || os(Linux)
    import Foundation
    import Testing
    import WendyE2ETesting

    enum DevEnrollmentAgent {
        /// ss reports the endpoints of each UNIX stream on separate rows.
        static func connected(_ text: String, socket: String, daemon: Int32, agent: Int32) -> Bool {
            var rows: [[Substring]] = []
            for line in text.split(separator: "\n") {
                let fields = line.split(whereSeparator: { $0.isWhitespace })
                if fields.count >= 9, fields[0] == "u_str", fields[1] == "ESTAB" {
                    rows.append(fields)
                }
            }
            let serverPID = "pid=\(daemon),"
            let clientPID = "pid=\(agent),"
            for server in rows where server[4] == socket && server[8].contains(serverPID) {
                guard let local = UInt64(server[5]), let peer = UInt64(server[7]), local > 0,
                    peer > 0
                else { continue }
                for client in rows where client[5] == server[7] && client[7] == server[5] {
                    if client[8].contains(clientPID) { return true }
                }
            }
            return false
        }

        static func withAgent(
            _ ordinal: Int,
            cli: WendyE2ESession,
            bins: URL,
            state: URL,
            socket: URL,
            daemon: Int32,
            port: Int = 50051,
            timeoutSeconds: Double = 45,
            scenarioCounters: URL? = nil,
            ready: @Sendable () async throws -> Void,
            body: @Sendable (WendyE2ELiveProcess) async throws -> Void
        ) async throws -> Int32 {
            try await AgentLifecycleFixture().requireClosedEndpoints(cli, port: port)
            let native = scenarioCounters ?? state.appendingPathComponent("native-\(ordinal)")
            if scenarioCounters == nil {
                try FileManager.default.createDirectory(
                    at: native,
                    withIntermediateDirectories: false,
                    attributes: [.posixPermissions: 0o700]
                )
            }
            let environment = [
                "PATH": "/usr/sbin:/usr/bin:/sbin:/bin", "HOME": state.path,
                "GOCOVERDIR": native.path, "WENDY_CONTAINERD_ADDR": socket.path,
                "WENDY_CONFIG_PATH": state.path,
                "WENDY_AGENT_PORT": String(port), "WENDY_LOCAL_SOCKET": "off",
                "WENDY_REGISTRY_ADDR": "127.0.0.1:0",
                "WENDY_OTEL_PORT": "0", "WENDY_OTEL_HTTP_PORT": "0",
                "WENDY_COLLECT_DMESG": "false",
                "WENDY_DATA_DIR": state.appendingPathComponent("episodes").path,
                "WENDY_TELEMETRY_DIR": state.appendingPathComponent("telemetry").path,
            ]
            let binary = bins.appendingPathComponent("wendy-agent")
            let pid = try await cli.withProcess(
                executable: binary.path,
                environment: environment,
                timeoutSeconds: timeoutSeconds,
                recording: .privateCommand
            ) { process in
                let pid = await process.pid
                let deadline = ContinuousClock.now.advanced(by: .seconds(15))
                while true {
                    let listeners = try await cli.run(
                        executable: "/usr/bin/ss",
                        arguments: ["-Hltnp", "sport = :\(port)"],
                        timeoutSeconds: 3
                    )
                    try listeners.requireSuccess()
                    let rows = listeners.stdout.split(separator: "\n")
                    if !rows.isEmpty {
                        var endpoints = Set<String>()
                        for row in rows {
                            let fields = row.split(whereSeparator: \.isWhitespace)
                            try #require(fields.count >= 6 && fields[0] == "LISTEN")
                            let endpoint = String(fields[3])
                            try #require(
                                ["127.0.0.1:\(port)", "[::1]:\(port)"].contains(endpoint)
                                    && fields[5].contains("pid=\(pid),")
                            )
                            try #require(endpoints.insert(endpoint).inserted)
                        }
                        try #require(endpoints.contains("127.0.0.1:\(port)"))
                        break
                    }
                    try #require(
                        ContinuousClock.now < deadline,
                        "Disposable Agent did not listen"
                    )
                    try await Task.sleep(for: .milliseconds(50))
                }
                try #require(
                    try FileManager.default.destinationOfSymbolicLink(
                        atPath: "/proc/\(pid)/exe"
                    ) == binary.path
                )
                try await ready()
                let peers = try await cli.run(
                    executable: "/usr/bin/ss",
                    arguments: ["-Hxnp"],
                    timeoutSeconds: 3,
                    recording: .privateCommand
                )
                try peers.requireSuccess()
                try #require(
                    connected(
                        peers.stdout,
                        socket: socket.path,
                        daemon: daemon,
                        agent: pid
                    ),
                    "Agent has no connected UNIX stream to the owned containerd"
                )
                try await body(process)
                return pid
            }
            let entries = try FileManager.default.contentsOfDirectory(atPath: native.path)
            let leaves = entries.filter {
                $0.hasPrefix("covcounters.")
                    && $0.split(separator: ".").dropFirst(2).first == Substring(String(pid))
            }
            try #require(!leaves.isEmpty)
            for leaf in leaves {
                try #require(entries.contains("covmeta." + leaf.split(separator: ".")[1]))
            }
            try await AgentLifecycleFixture().requireClosedEndpoints(cli, port: port)
            return pid
        }
    }
#endif
