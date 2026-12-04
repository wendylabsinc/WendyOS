#if os(macOS) || os(Linux)
    import Foundation
    import WendyE2ETesting
    #if os(Linux)
        import Glibc
    #else
        import Darwin
    #endif

    extension ServicePostStart {
        /// Match the managed-port preflight on both wildcard families before writing a project.
        static func requireAvailable(_ port: Int) throws {
            guard let number = UInt16(exactly: port), number > 0 else {
                throw AppTerminalError("Invalid service port")
            }
            var held = [Int32]()
            defer { for fd in held { _ = close(fd) } }
            for family in [AF_INET, AF_INET6] {
                #if os(Linux)
                    let fd = socket(family, Int32(SOCK_STREAM.rawValue), 0)
                #else
                    let fd = socket(family, SOCK_STREAM, 0)
                #endif
                if fd < 0 && family == AF_INET6 && errno == EAFNOSUPPORT { continue }
                guard fd >= 0 else { throw POSIXError(.init(rawValue: errno) ?? .EIO) }
                held.append(fd)
                var rc: Int32
                if family == AF_INET {
                    var addr = sockaddr_in()
                    addr.sin_family = sa_family_t(family)
                    addr.sin_port = number.bigEndian
                    rc = withUnsafePointer(to: &addr) {
                        $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                            bind(fd, $0, socklen_t(MemoryLayout<sockaddr_in>.size))
                        }
                    }
                } else {
                    var yes: Int32 = 1
                    guard
                        setsockopt(
                            fd,
                            Int32(IPPROTO_IPV6),
                            IPV6_V6ONLY,
                            &yes,
                            socklen_t(MemoryLayout<Int32>.size)
                        ) == 0
                    else {
                        throw POSIXError(.init(rawValue: errno) ?? .EIO)
                    }
                    var addr = sockaddr_in6()
                    addr.sin6_family = sa_family_t(family)
                    addr.sin6_port = number.bigEndian
                    rc = withUnsafePointer(to: &addr) {
                        $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                            bind(fd, $0, socklen_t(MemoryLayout<sockaddr_in6>.size))
                        }
                    }
                }
                guard rc == 0, listen(fd, 1) == 0 else {
                    throw POSIXError(.init(rawValue: errno) ?? .EIO)
                }
            }
        }

        static func compileHook(_ cli: WendyE2ESession, directory: URL) async throws -> URL {
            let source = HTTPAppFixture.supportDirectory.deletingLastPathComponent()
                .deletingLastPathComponent()
                .deletingLastPathComponent().appendingPathComponent(
                    "swift/Scripts/Fixtures/service-hooks/PostStart.swift"
                )
            let binary = directory.appendingPathComponent("post-start")
            let compiled = try await cli.run(
                executable: "/usr/bin/env",
                arguments: ["swiftc", source.path, "-o", binary.path],
                timeoutSeconds: 60
            )
            try compiled.requireSuccess()
            return binary
        }

        static func configure(
            project: URL,
            app: String,
            fast: Int,
            slow: Int,
            hook: URL,
            journal: URL
        ) throws {
            try requireAvailable(fast)
            try requireAvailable(slow)
            guard fast != slow else { throw AppTerminalError("Duplicate service port") }
            func action(_ label: String, port: Int) -> [String: [String: String]] {
                let args = [
                    hook.path, journal.path, label, "${WENDY_APP_ID}", "${WENDY_SERVICE_NAME}",
                    String(port),
                ]
                return [
                    "postStart": [
                        "cli": "exec " + args.map(HTTPAppFixture.quote).joined(separator: " ")
                    ]
                ]
            }
            var services: [String: [String: Any]] = [:]
            for (role, port) in [("fast", fast), ("slow", slow)] {
                let context = project.appendingPathComponent(role)
                try FileManager.default.createDirectory(
                    at: context,
                    withIntermediateDirectories: false
                )
                try FileManager.default.copyItem(
                    at: project.appendingPathComponent("main.py"),
                    to: context.appendingPathComponent("main.py")
                )
                var entry = "import os, sys, time\nfrom pathlib import Path\n"
                if role == "slow" {
                    entry += """
                        Path('/tmp/e2e-hook-started').write_text(str(time.monotonic_ns()))
                        while not Path('/tmp/e2e-hook-release').exists():
                            time.sleep(0.03)

                        """
                }
                entry += "os.execv(sys.executable, [sys.executable, '-u', 'main.py'])\n"
                try Data(entry.utf8).write(
                    to: context.appendingPathComponent("entry.py"),
                    options: .withoutOverwriting
                )
                let dockerfile = """
                    FROM \(HTTPAppFixture.prebuiltImage)
                    WORKDIR /app
                    COPY entry.py main.py ./
                    CMD ["python3","-u","entry.py"]

                    """
                try Data(dockerfile.utf8).write(
                    to: context.appendingPathComponent("Dockerfile"),
                    options: .withoutOverwriting
                )
                services[role] = [
                    "context": role, "entitlements": [["type": "network", "mode": "host"]],
                    "env": ["E2E_HTTP_VERSION": role, "E2E_HTTP_PORT": String(port)],
                    "readiness": ["tcpSocket": ["port": port], "timeoutSeconds": 120],
                    "hooks": action(role, port: port),
                ]
            }
            services["fast"]?["dependsOn"] = ["slow"]
            let manifest: [String: Any] = [
                "appId": app, "platform": "linux", "version": "1.0.0", "services": services,
                "hooks": action("group", port: 0),
            ]
            try JSONSerialization.data(
                withJSONObject: manifest,
                options: [.sortedKeys, .withoutEscapingSlashes]
            )
            .write(to: project.appendingPathComponent("wendy.json"), options: .atomic)
        }

        static func run(_ cli: WendyE2ESession, app: HTTPAppFixture, slow: Int) async throws {
            guard let path = cli.workingDirectory, let home = cli.env["HOME"] else {
                throw AppTerminalError("Missing scenario sandbox")
            }
            let project = URL(fileURLWithPath: path).appendingPathComponent(app.app)
            let work = project.appendingPathComponent("hook-evidence")
            try FileManager.default.createDirectory(at: work, withIntermediateDirectories: false)
            let journalURL = work.appendingPathComponent("journal.jsonl")
            try Data().write(to: journalURL, options: .withoutOverwriting)
            defer {
                if let bytes = try? journal(journalURL) {
                    print("Hook journal: " + String(decoding: bytes, as: UTF8.self))
                }
            }
            let observer = try await compileHook(cli, directory: work)
            try configure(
                project: project,
                app: app.app,
                fast: app.port,
                slow: slow,
                hook: observer,
                journal: journalURL
            )
            let args = [
                "WENDY_RUN_NO_CLOUD_FALLBACK=1", "WENDY_BUILDX_BUILDER=" + app.app,
                "DOCKER_HOST=unix:///run/docker.sock",
                "XDG_CACHE_HOME=" + home + "/cache-" + app.app, "wendy", "--json", "--device",
                app.device,
                "run", "--prefix", app.app, "--builder", "docker", "--skip-cloud-registration",
                "--no-restart",
            ]
            try await cli.withProcess(
                executable: "/usr/bin/env",
                arguments: args,
                timeoutSeconds: 370,
                terminationGraceSeconds: 20
            ) { attached in
                func tasks() async throws -> [String: Int] {
                    let table = try await ComposeBuildArguments.output(
                        cli,
                        HTTPAppFixture.managedContainerd + ["tasks", "list"]
                    )
                    return try HTTPAppFixture.managedServicePIDs(
                        table,
                        app: app.app,
                        roles: ["fast", "slow"]
                    )
                }
                let (_, early) = try await wait(
                    attached,
                    app: app.app,
                    journal: journalURL,
                    labels: ["fast", "group"],
                    seconds: 240
                )
                let pids = try await tasks()
                guard let group = early["group"], let table = group.taskTable,
                    let entered = group.entryTicks,
                    let born = group.births, let fastBirth = born["fast"],
                    let slowBirth = born["slow"],
                    slowBirth > 0, slowBirth <= fastBirth, fastBirth <= entered,
                    try HTTPAppFixture.managedServicePIDs(
                        table,
                        app: app.app,
                        roles: ["fast", "slow"]
                    ) == pids,
                    try born == pids.mapValues(HTTPAppFixture.taskStartTicks)
                else {
                    throw AppTerminalError(
                        "Group hook did not observe both original tasks at entry"
                    )
                }
                let fast = try await HTTPAppFixture.managedServiceResponse(cli, port: app.port)
                try match(early["fast"], direct: fast, app: app.app, role: "fast")
                guard try !MCPAppFixture.acceptsLoopback(port: slow) else {
                    throw AppTerminalError("Slow service was ready before release")
                }
                print(
                    "Before slow release: processes \(pids), fast instance \(fast.instance), slow port \(slow) refused"
                )
                let released = try await release(cli, app: app.app)
                let (bytes, ready) = try await wait(
                    attached,
                    app: app.app,
                    journal: journalURL,
                    labels: ["fast", "group", "slow"],
                    seconds: 30
                )
                let slowHTTP = try await HTTPAppFixture.managedServiceResponse(cli, port: slow)
                try match(ready["slow"], direct: slowHTTP, app: app.app, role: "slow")
                guard try await tasks() == pids, slowHTTP.instance != fast.instance else {
                    throw AppTerminalError("Service identity changed or was shared")
                }
                try requireRelease(ready, released: released)
                let current = try await HTTPAppFixture.managedServiceResponse(cli, port: app.port)
                guard current.app == app.app, current.version == "fast",
                    current.instance == fast.instance,
                    current.requests > fast.requests, let hook = ready["fast"]
                else { throw AppTerminalError("Fast service changed during release") }
                try await stop(attached, hookPID: hook.pid)
                guard try journal(journalURL) == bytes else {
                    throw AppTerminalError("Journal changed during shutdown")
                }
                print(
                    "After release: fast \(current.instance) request \(current.requests), slow \(slowHTTP.instance) request \(slowHTTP.requests), reaped foreground hook \(hook.pid)"
                )
            }
        }
    }
#endif
