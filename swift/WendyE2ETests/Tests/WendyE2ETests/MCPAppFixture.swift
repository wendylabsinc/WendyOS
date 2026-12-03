#if os(macOS) || os(Linux)
    import Foundation
    #if os(Linux)
        import Glibc
    #else
        import Darwin
    #endif
    import Testing
    import WendyE2ETesting

    actor MCPAppFixture {
        let fixture: HTTPAppFixture
        private let companionWheels: String?
        let peer: HTTPAppFixture?
        private var projects: [HTTPAppFixture] { [fixture] + (peer.map { [$0] } ?? []) }
        private var initialInventory: [HTTPAppFixture.App]?

        init(withPeer: Bool = false, companionWheels: String? = nil) throws {
            self.companionWheels = companionWheels
            if companionWheels != nil {
                self.fixture = try HTTPAppFixture(
                    device: HTTPAppFixture.managedSelector,
                    mode: .sourceBuild,
                    managedPort: Int.random(in: 30_000...49_999),
                    allowKeylessInventoryWarning: true
                )
                self.peer = try HTTPAppFixture(
                    device: HTTPAppFixture.managedSelector,
                    mode: .sourceBuild,
                    managedPort: 8091,
                    allowKeylessInventoryWarning: true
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
            managedLoopback
                && ProcessInfo.processInfo.environment["WENDY_E2E_SOURCE_BUILD"] == "true"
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

        static func prepareValidProject(_ cli: WendyE2ESession) async throws -> String {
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

    }

    extension MCPAppFixture {
        func prepare(_ cli: WendyE2ESession, device: String) async throws {
            // The HTTP fixture uses the Agent's default port for app cleanup.
            try #require(device == "127.0.0.1:50051" && !WendyE2EEnvironment.parallel)
            try await Self.requireManagedListener(cli, device: device)
            for key in [
                "WENDY_AGENT_SOCKET", "DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_CONFIG",
                "BUILDX_CONFIG",
            ] {
                try #require(
                    (ProcessInfo.processInfo.environment[key] ?? "").isEmpty,
                    "Unset \(key) in the isolated guest"
                )
            }
            let before = try await fixture.inventory(cli)
            for project in projects {
                try #require(
                    !before.contains { $0.name == project.app || $0.httpPort == project.port }
                )
                try await Self.runtimeResources(cli, project, clean: false)
            }
            // after also runs when before fails. Only clean resources whose names we checked.
            initialInventory = before
            for project in projects {
                if let companionWheels, project.app == peer?.app {
                    try await MCPCompanion.prepare(
                        cli,
                        app: project.app,
                        wheelhouse: companionWheels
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
                    if try await project.inventory(cli).contains(where: { $0.name == project.app })
                    {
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
                before: { cli, agent in try await self.prepare(cli, device: agent.machine.address)
                },
                after: { cli, _ in try await self.cleanUp(cli) }
            )
        }

        private static func runtimeResources(
            _ cli: WendyE2ESession,
            _ fixture: HTTPAppFixture,
            clean: Bool
        ) async throws {
            let q = LocalCLIAssertions.quote
            let app = fixture.app
            var errors: [String] = []
            for (listing, removal, isBuilder) in [
                ("docker buildx ls --format '{{.Name}}'", "docker buildx rm", true),
                ("docker image ls --format '{{.Repository}}:{{.Tag}}'", "docker image rm", false),
                ("ctr -n default images ls -q", "ctr -n default images rm", false),
            ] {
                func owned() async throws -> Set<String> {
                    let lines = try await cli.sh(listing) { result in
                        try result.requireSuccess()
                        return result.stdout.split(separator: "\n").map(String.init)
                    }
                    return Set(
                        lines.filter { name in
                            isBuilder
                                ? [app, app + "-oci", app + "-mtls"].contains(name)
                                : name.split(separator: "/").last == Substring(app + ":latest")
                        }
                    )
                }
                do {
                    if clean {
                        for ref in try await owned().sorted() {
                            do { try await cli.sh(removal + " " + q(ref)) } catch {
                                errors.append("Removing \(ref): \(error)")
                            }
                        }
                    }
                    let remaining = try await owned()
                    if !remaining.isEmpty { errors.append("Unexpected \(listing): \(remaining)") }
                } catch { errors.append("\(listing): \(error)") }
            }
            try #require(errors.isEmpty, "\(errors)")
            let containers = try await output(cli, "ctr -n default containers ls -q")
            try #require(!containers.split(separator: "\n").contains(Substring(app)))
            try requireFreeTCPPort(fixture.port)
        }

        static func output(_ cli: WendyE2ESession, _ command: String) async throws -> String {
            try await cli.sh(command) { result in
                try result.requireSuccess()
                return result.stdout
            }
        }

        /// Probe the same wildcard IPv4 bind the application will need.
        private static func requireFreeTCPPort(_ port: Int) throws {
            #if os(Linux)
                let fd = socket(AF_INET, Int32(SOCK_STREAM.rawValue), 0)
                try #require(fd >= 0)
                defer { _ = close(fd) }
                var yes: Int32 = 1
                let reuse = setsockopt(
                    fd,
                    SOL_SOCKET,
                    SO_REUSEADDR,
                    &yes,
                    socklen_t(MemoryLayout<Int32>.size)
                )
                try #require(reuse == 0, "SO_REUSEADDR failed with errno \(errno)")
                var address = sockaddr_in()
                address.sin_family = sa_family_t(AF_INET)
                address.sin_port = UInt16(port).bigEndian
                let status = withUnsafePointer(to: &address) { ptr in
                    ptr.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                        bind(fd, $0, socklen_t(MemoryLayout<sockaddr_in>.size))
                    }
                }
                try #require(status == 0, "Port \(port) bind failed with errno \(errno)")
            #else
                throw MCPFailure("Managed MCP deployments require Linux")
            #endif
        }

        static func identity(
            _ cli: WendyE2ESession,
            device: String
        ) async throws -> [String: String] {
            let observation = try await cli.run(
                executable: "wendy",
                arguments: ["--json", "--device", device, "device", "info"],
                environment: try MCPClient.environment(cli),
                timeoutSeconds: 15
            )
            try observation.requireSuccess()
            let raw = observation.stdout
            let info = try FirstAppFixture.object(raw)
            var result: [String: String] = [:]
            for (mcp, key) in [
                ("version", "version"), ("os", "os"), ("cpu_architecture", "cpuArchitecture"),
            ] {
                let value = try #require(info[key] as? String)
                try #require(!value.isEmpty)
                result[mcp] = value
            }
            return result
        }

        /// Check the deployment URL belongs to an actual guest interface before fetching it.
        static func ready(
            _ cli: WendyE2ESession,
            app: HTTPAppFixture,
            receipt: [String: Any]
        ) async throws -> HTTPAppFixture.Response {
            try #require(
                receipt["app"] as? String == app.app && receipt["status"] as? String == "ready"
                    && receipt["readiness"] as? String == "passed"
            )
            let endpoint = try #require((receipt["url"] as? String).flatMap(URL.init(string:)))
            try #require(endpoint.scheme == "http" && endpoint.port == app.port)
            let host = try #require(endpoint.host)
            let interfaces = try await output(cli, "ip -j address show")
            let rows = try #require(
                try JSONSerialization.jsonObject(with: Data(interfaces.utf8)) as? [[String: Any]]
            )
            let addresses = rows.flatMap { $0["addr_info"] as? [[String: Any]] ?? [] }
            try #require(addresses.contains { $0["local"] as? String == host })
            var url = URLComponents()
            url.scheme = "http"
            url.host = host
            url.port = app.port
            url.path = "/ready"
            return try await httpResponse(cli, app: app, endpoint: try #require(url.string))
        }

        /// The app's HTTP 200 and per-process identity independently confirm MCP readiness.
        static func httpResponse(
            _ cli: WendyE2ESession,
            app: HTTPAppFixture,
            endpoint: String? = nil
        ) async throws -> HTTPAppFixture.Response {
            let reply = try await cli.run(
                executable: "curl",
                arguments: [
                    "--noproxy", "*", "--silent", "--show-error", "--max-time", "3",
                    "--write-out", "\n%{http_code}", endpoint ?? app.url,
                ],
                timeoutSeconds: 5
            )
            try reply.requireSuccess()
            let boundary = try #require(reply.stdout.lastIndex(of: "\n"))
            try #require(reply.stdout[reply.stdout.index(after: boundary)...] == "200")
            let response = try JSONDecoder().decode(
                HTTPAppFixture.Response.self,
                from: Data(reply.stdout[..<boundary].utf8)
            )
            try #require(
                response.app == app.app && response.version == "1.0.0" && response.requests > 0
            )
            try #require(UUID(uuidString: response.instance) != nil)
            return response
        }
    }

    extension HTTPAppFixture {
        var deploymentArguments: [String: Any] {
            [
                "project_path": app, "wait_ready": true, "timeout_seconds": 240,
                "readiness_timeout_seconds": 30,
            ]
        }
    }

    extension MCPClient {
        func connect(_ device: String) async throws {
            let reply = try await text("device_connect", ["device": device])
            try #require(reply == "connected to " + device)
            let status = try await object("wendy_status")
            try #require(status["auth"] as? String == "logged_out")
            try #require(
                (status["command_target"] as? [String: Any])?["device"] as? String == device
            )
        }
    }

    extension MCPAppFixture {
        /// ECONNREFUSED is the specific stopped-app observation.
        static func acceptsLoopback(port: Int) throws -> Bool {
            #if os(Linux)
                let fd = socket(AF_INET, Int32(SOCK_STREAM.rawValue | SOCK_NONBLOCK.rawValue), 0)
            #else
                let fd = socket(AF_INET, SOCK_STREAM, 0)
            #endif
            guard fd >= 0 else { throw MCPFailure("loopback socket errno \(errno)") }
            defer { _ = close(fd) }
            #if os(macOS)
                guard fcntl(fd, F_SETFL, O_NONBLOCK) == 0 else {
                    throw MCPFailure("fcntl errno \(errno)")
                }
            #endif
            var address = sockaddr_in()
            address.sin_family = sa_family_t(AF_INET)
            address.sin_port = UInt16(port).bigEndian
            address.sin_addr.s_addr = inet_addr("127.0.0.1")
            let deadline = ContinuousClock.now + .seconds(2)
            let status = withUnsafePointer(to: &address) { ptr in
                ptr.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                    connect(fd, $0, socklen_t(MemoryLayout<sockaddr_in>.size))
                }
            }
            if status == 0 { return true }
            var code = errno
            if code == EINPROGRESS || code == EINTR {
                code = try pendingConnectError(fd, port: port, until: deadline)
            }
            switch code {
            case 0: return true
            case ECONNREFUSED: return false
            default: throw MCPFailure("Unexpected loopback connect error \(code) for port \(port)")
            }
        }

        static func pendingConnectError(
            _ fd: Int32,
            port: Int,
            until deadline: ContinuousClock.Instant
        ) throws -> Int32 {
            var code: Int32 = 0
            var interest = pollfd(fd: fd, events: Int16(POLLOUT), revents: 0)
            while true {
                let (seconds, attoseconds) = ContinuousClock.now.duration(to: deadline)
                    .components
                let millis = seconds * 1000 + attoseconds / 1_000_000_000_000_000
                guard millis > 0 else {
                    throw MCPFailure("Loopback connect to port \(port) timed out")
                }
                let events = poll(&interest, 1, Int32(millis))
                if events < 0 && errno == EINTR { continue }
                guard events != 0 else {
                    throw MCPFailure("Loopback connect to port \(port) timed out")
                }
                guard events > 0 else { throw MCPFailure("Loopback poll errno \(errno)") }
                var size = socklen_t(MemoryLayout<Int32>.size)
                guard getsockopt(fd, SOL_SOCKET, SO_ERROR, &code, &size) == 0 else {
                    throw MCPFailure("SO_ERROR errno \(errno)")
                }
                return code
            }
        }
    }
#endif
