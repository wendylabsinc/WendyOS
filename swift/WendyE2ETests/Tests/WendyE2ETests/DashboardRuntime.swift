#if os(Linux) || os(macOS)
    import Foundation
    import Testing
    import WendyE2ETesting
    #if os(Linux)
        import Glibc
    #else
        import Darwin
    #endif

    /// Observations made independently of the two CLI terminal screens.
    struct DashboardRuntime {
        let cli: WendyE2ESession
        let app, peer: HTTPAppFixture
        let instance, peerInstance: String
        var names: Set<String> { [app.app, peer.app + "_web"] }

        static func request(
            _ target: HTTPAppFixture,
            using cli: WendyE2ESession,
            port: Int? = nil,
            version: String = "1.0.0",
            retry: Bool = false
        ) async throws -> HTTPAppFixture.Response {
            var arguments = [
                "LC_ALL=C", "curl", "--disable", "--noproxy", "*", "--no-location", "--silent",
                "--show-error", "--max-time", "2", "--write-out", "\n%{http_code}",
            ]
            if retry { arguments.append("--verbose") }
            let port = port ?? target.port
            arguments.append("http://\(target.httpHost):\(port)/ready")
            let deadline = ContinuousClock.now.advanced(by: .seconds(10))
            while true {
                let result = try await cli.run(
                    executable: "/usr/bin/env",
                    arguments: arguments,
                    timeoutSeconds: 5
                )
                // A detached start can acknowledge before the process listens.
                // An HTTP response already came from a listener and is conclusive.
                if retry, .now < deadline,
                    Self.connectionRefused(
                        exit: result.status.exitCode,
                        output: result.stdout,
                        diagnostic: result.stderr,
                        port: port
                    )
                {
                    try await Task.sleep(for: .milliseconds(200))
                    continue
                }
                try result.requireSuccess()
                return try Self.readyResponse(result.stdout, for: target.app, version: version)
            }
        }

        static func connectionRefused(
            exit: Int?,
            output: String,
            diagnostic: String,
            port: Int
        ) -> Bool {
            exit == 7 && output == "\n000"
                && diagnostic.split(separator: "\n").contains {
                    $0.hasPrefix("* connect to 127.0.0.1 port \(port) ")
                        && $0.hasSuffix("failed: Connection refused")
                }
        }

        static func readyResponse(
            _ output: String,
            for app: String,
            version: String = "1.0.0"
        ) throws -> HTTPAppFixture.Response {
            guard let separator = output.lastIndex(of: "\n"),
                output[output.index(after: separator)...] == "200"
            else {
                throw DashboardFailure("Expected HTTP 200 from the serving app's /ready endpoint")
            }
            let reply = try JSONDecoder().decode(
                HTTPAppFixture.Response.self,
                from: Data(output[..<separator].utf8)
            )
            try #require(reply.app == app && reply.version == version && reply.requests > 0)
            try #require(
                UUID(uuidString: reply.instance)?.uuidString.lowercased() == reply.instance
            )
            return reply
        }

        struct Tasks: Equatable {
            let pids: [String: Int]
            let inspectorCreated: String?
            func removing(_ name: String) -> Self {
                Self(pids: pids.filter { $0.key != name }, inspectorCreated: inspectorCreated)
            }
        }

        static let inspector = "wendy-ros2-system-cli"
        static let digest =
            "sha256:eed8ef1cd1cad7e70b0481859e72fa8d21f5c0da420b77d0c21e642e54ab557c"

        static func parseTasks(_ text: String, expected: Set<String>) throws -> [String: Int] {
            let rows = text.split(whereSeparator: \.isNewline).map {
                $0.split(whereSeparator: \.isWhitespace)
            }
            guard rows.first == ["TASK", "PID", "STATUS"] else {
                throw DashboardFailure("Unexpected ctr task header")
            }
            var tasks: [String: Int] = [:]
            for row in rows.dropFirst() {
                guard row.count == 3, let pid = Int(row[1]), pid > 0, row[2] == "RUNNING",
                    tasks.updateValue(pid, forKey: String(row[0])) == nil
                else { throw DashboardFailure("Invalid or duplicate task") }
            }
            guard Set(tasks.keys).subtracting([inspector]) == expected,
                Set(tasks.values).count == tasks.count
            else { throw DashboardFailure("Unexpected dashboard task inventory: \(tasks)") }
            return tasks
        }

        static func inspectorIdentity(_ raw: String) throws -> String {
            struct Info: Decodable {
                struct SpecInfo: Decodable {
                    struct ProcessInfo: Decodable { let args: [String] }
                    let process: ProcessInfo
                }
                let ID, SnapshotKey, Snapshotter, Image, CreatedAt: String
                let Labels: [String: String]
                let Spec: SpecInfo
            }
            let info = try JSONDecoder().decode(Info.self, from: Data(raw.utf8))
            guard info.ID == inspector, info.SnapshotKey == inspector,
                info.Snapshotter == "overlayfs",
                info.Image == "ghcr.io/wendylabsinc/wendy-ros2-inspector@" + digest,
                !info.CreatedAt.isEmpty, info.Spec.process.args == ["sleep", "infinity"],
                info.Labels.filter({ $0.key.hasPrefix("sh.wendy/") }) == [
                    "sh.wendy/ros2.system-cli": "humble", "sh.wendy/ros2.rmw": "rmw_fastrtps_cpp",
                    "sh.wendy/ros2.inspector.version": digest,
                ]
            else { throw DashboardFailure("Unexpected ROS system inspector identity") }
            return info.CreatedAt
        }

        func tasks(_ expected: Set<String>) async throws -> Tasks {
            func ctr(_ args: [String]) async throws -> String {
                let result = try await cli.run(
                    executable: "ctr",
                    arguments: ["--address", "/run/containerd/containerd.sock", "-n", "default"]
                        + args,
                    timeoutSeconds: 5
                )
                try result.requireSuccess()
                return result.stdout
            }
            let tasks = try Self.parseTasks(try await ctr(["tasks", "list"]), expected: expected)
            let created =
                tasks[Self.inspector] == nil
                ? nil
                : try await Self.inspectorIdentity(ctr(["containers", "info", Self.inspector]))
            return Tasks(pids: tasks, inspectorCreated: created)
        }

        static func requireRefused(_ port: Int) throws {
            #if os(Linux)
                let stream = Int32(SOCK_STREAM.rawValue)
            #else
                let stream = SOCK_STREAM
            #endif
            let fd = socket(AF_INET, stream, 0)
            guard fd >= 0 else { throw DashboardFailure("Could not create loopback probe") }
            defer { _ = close(fd) }
            guard fcntl(fd, F_SETFL, O_NONBLOCK) == 0, let validPort = UInt16(exactly: port) else {
                throw DashboardFailure("Invalid loopback probe")
            }
            var address = sockaddr_in()
            address.sin_family = sa_family_t(AF_INET)
            address.sin_port = validPort.bigEndian
            address.sin_addr.s_addr = inet_addr("127.0.0.1")
            let rc = withUnsafePointer(to: &address) { ptr in
                ptr.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                    connect(fd, $0, socklen_t(MemoryLayout<sockaddr_in>.size))
                }
            }
            if rc == -1 && errno == ECONNREFUSED { return }
            guard rc == -1 && errno == EINPROGRESS else {
                throw DashboardFailure("Stopped target did not refuse TCP")
            }
            var item = pollfd(fd: fd, events: Int16(POLLOUT), revents: 0)
            var code: Int32 = 0
            var size = socklen_t(MemoryLayout.size(ofValue: code))
            guard poll(&item, 1, 2000) == 1,
                getsockopt(fd, SOL_SOCKET, SO_ERROR, &code, &size) == 0,
                code == ECONNREFUSED
            else { throw DashboardFailure("Stopped target did not refuse TCP") }
        }
    }
#endif
