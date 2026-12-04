#if os(macOS) || os(Linux)
    import Foundation
    import WendyE2ETesting
    #if os(Linux)
        import Glibc
    #else
        import Darwin
    #endif

    enum ComposeWatch {
        static let change = "↻ change detected — redeploying..."
        static let success = "✓ redeployed in "
        static let failure = "✗ deploy failed:"
        static let stopping = "Stopping watch."

        struct Service {
            let pid: Int
            let birth: UInt64
            let http: HTTPAppFixture.Response
        }

        struct Pair {
            let web, sibling: Service
        }

        struct Journey {
            let before, updated, afterInterrupt: Pair
        }

        static func validate(
            _ transcript: [UInt8],
            beforeSignal: Int,
            afterSignal: Int,
            cycles: Int = 2
        ) throws {
            guard 0 <= beforeSignal, beforeSignal <= afterSignal, afterSignal <= transcript.count
            else { throw AppTerminalError("Invalid watch transcript offsets") }
            var events = [String]()
            var acknowledged = false
            var cancellationSeen = false
            var offset = 0
            while offset < transcript.count {
                let interrupted = offset >= beforeSignal
                let definitelyAfter = offset >= afterSignal
                let end =
                    transcript[offset...].firstIndex { $0 == 10 || $0 == 13 } ?? transcript.count
                let bytes = transcript[offset..<end]
                offset = end
                if offset < transcript.count && transcript[offset] == 13 { offset += 1 }
                if offset < transcript.count && transcript[offset] == 10 { offset += 1 }
                let line = String(decoding: bytes, as: UTF8.self).trimmingCharacters(
                    in: .whitespacesAndNewlines
                )
                if line.contains(failure) {
                    let allowed = [
                        failure + " context canceled (still watching)",
                        failure
                            + " rpc error: code = Canceled desc = context canceled (still watching)",
                    ]
                    guard definitelyAfter, acknowledged, !cancellationSeen, allowed.contains(line)
                    else { throw AppTerminalError("Watch reported a failed deployment: " + line) }
                    cancellationSeen = true
                } else if line.contains("watch error:") {
                    throw AppTerminalError(line)
                } else if line == stopping {
                    guard interrupted else {
                        throw AppTerminalError("Watcher stopped before SIGINT")
                    }
                    acknowledged = true
                } else if line == change || line.hasPrefix(success) {
                    guard !interrupted else {
                        throw AppTerminalError("Unexpected deployment while stopping: " + line)
                    }
                    events.append(line == change ? "start" : "success")
                }
            }
            guard events == Array(repeating: ["start", "success"], count: cycles).flatMap({ $0 })
            else {
                throw AppTerminalError(
                    "Unexpected watch deployment sequence " + events.joined(separator: ", ")
                )
            }
        }

        /// Keep both loopback reservations until both binds have succeeded.
        static func requireAvailablePorts(_ ports: [Int]) throws {
            var sockets = [Int32]()
            defer { for fd in sockets { _ = close(fd) } }
            for port in ports {
                guard let number = UInt16(exactly: port), number > 0 else {
                    throw AppTerminalError("Invalid service port")
                }
                #if os(Linux)
                    let fd = socket(AF_INET, Int32(SOCK_STREAM.rawValue), 0)
                #else
                    let fd = socket(AF_INET, SOCK_STREAM, 0)
                #endif
                guard fd >= 0 else { throw POSIXError(.init(rawValue: errno) ?? .EIO) }
                sockets.append(fd)
                var addr = sockaddr_in()
                addr.sin_family = sa_family_t(AF_INET)
                addr.sin_port = number.bigEndian
                addr.sin_addr.s_addr = inet_addr("127.0.0.1")
                let rc = withUnsafePointer(to: &addr) { p in
                    p.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                        bind(fd, $0, socklen_t(MemoryLayout<sockaddr_in>.size))
                    }
                }
                guard rc == 0 else { throw POSIXError(.init(rawValue: errno) ?? .EIO) }
            }
        }

        static func pair(_ data: Data, webPort: Int, siblingPort: Int, edited: Bool) throws -> Data
        {
            guard var compose = try JSONSerialization.jsonObject(with: data) as? [String: Any],
                var services = compose["services"] as? [String: [String: Any]],
                let original = services["web"]
            else { throw AppTerminalError("Expected the prepared Compose web service") }
            for (name, port, version) in [
                ("web", webPort, edited ? "2.0.0" : "1.0.0"),
                ("sibling", siblingPort, "sibling-v1"),
            ] {
                var service = original
                service["environment"] = [
                    "E2E_HTTP_PORT": String(port), "E2E_HTTP_VERSION": version,
                ]
                services[name] = service
            }
            compose["services"] = services
            return try JSONSerialization.data(
                withJSONObject: compose,
                options: [.sortedKeys, .withoutEscapingSlashes]
            )
        }

        static func replace(_ path: URL, with bytes: Data, original: Data) throws {
            guard try Data(contentsOf: path) == original else {
                throw AppTerminalError("Compose input changed before watch edit")
            }
            // An atomic write inside the project can create a second fsnotify event.
            let temp = path.deletingLastPathComponent().deletingLastPathComponent()
                .appendingPathComponent("compose-watch-edit-" + UUID().uuidString)
            try bytes.write(to: temp, options: .withoutOverwriting)
            if rename(temp.path, path.path) != 0 {
                let error = POSIXError(.init(rawValue: errno) ?? .EIO)
                try FileManager.default.removeItem(at: temp)
                throw error
            }
        }

        static func waitForCycle(_ process: WendyE2ELiveProcess, cycle: Int) async throws {
            let deadline = ContinuousClock.now.advanced(by: .seconds(90))
            while true {
                do {
                    let exit = try await process.wait(deadline: .now)
                    throw AppTerminalError(
                        "Watch exited before deployment \(cycle), code \(exit.code), signal \(exit.signal)"
                    )
                } catch WendyE2ELiveProcessError.deadlineExceeded(operation: "wait") {}
                let bytes = try await process.stdoutSnapshot()
                let output = String(decoding: bytes, as: UTF8.self)
                guard !output.contains(failure), !output.contains("watch error:") else {
                    throw AppTerminalError("Watch failed during deployment \(cycle)")
                }
                if output.components(separatedBy: success).count > cycle { return }
                guard ContinuousClock.now < deadline else {
                    throw AppTerminalError("Watch deployment \(cycle) timed out")
                }
                try await Task.sleep(for: .milliseconds(100))
            }
        }

        struct Interrupt {
            let before, after: Int

            static func send(to watcher: WendyE2ELiveProcess) async throws -> Self {
                // Both snapshots drain the same ordered pipe to EAGAIN. Bytes arriving in
                // the observed signal-delivery window cannot prove a subsequent cancellation.
                let before = try await watcher.stdoutSnapshot().count
                try await watcher.signal(SIGINT, deadline: .now.advanced(by: .seconds(3)))
                let after = try await watcher.stdoutSnapshot().count
                return Self(before: before, after: after)
            }

            func requireStopped(_ watcher: WendyE2ELiveProcess) async throws {
                let exit = try await watcher.wait(deadline: .now.advanced(by: .seconds(10)))
                guard exit.isSuccess else {
                    throw AppTerminalError("Watch did not exit successfully after SIGINT")
                }
                let transcript = try await watcher.stdoutSnapshot()
                try validate(transcript, beforeSignal: before, afterSignal: after)
                print(
                    "Detached watch SIGINT transcript byte offsets \(before)..\(after), final \(transcript.count)"
                )
            }
        }

        static func run(
            _ cli: WendyE2ESession,
            app: HTTPAppFixture,
            siblingPort: Int
        ) async throws -> Journey {
            guard let work = cli.workingDirectory else {
                throw AppTerminalError("Missing scenario working directory")
            }
            let path = URL(fileURLWithPath: work).appendingPathComponent(app.app + "/compose.yml")
            try requireAvailablePorts([app.port, siblingPort])
            let prepared = try Data(contentsOf: path)
            let first = try pair(
                prepared,
                webPort: app.port,
                siblingPort: siblingPort,
                edited: false
            )
            let second = try pair(
                prepared,
                webPort: app.port,
                siblingPort: siblingPort,
                edited: true
            )
            try first.write(to: path, options: .atomic)
            @Sendable func snapshot() async throws -> Pair {
                let listing = try await cli.run(
                    executable: "/usr/bin/env",
                    arguments: HTTPAppFixture.managedContainerd + ["tasks", "list"],
                    timeoutSeconds: 5,
                    requireUTF8: true
                )
                try listing.requireSuccess()
                let pids = try HTTPAppFixture.managedServicePIDs(
                    listing.stdout,
                    app: app.app,
                    roles: ["web", "sibling"]
                )
                @Sendable func service(_ role: String, _ port: Int) async throws -> Service {
                    guard let pid = pids[role] else {
                        throw AppTerminalError("Missing watched service " + role)
                    }
                    let birth = try HTTPAppFixture.taskStartTicks(pid)
                    let response = try await HTTPAppFixture.managedServiceResponse(cli, port: port)
                    try await HTTPAppFixture.requireServiceListener(cli, port: port, pid: pid)
                    guard response.app == app.app, try HTTPAppFixture.taskStartTicks(pid) == birth
                    else { throw AppTerminalError("HTTP task changed during observation: " + role) }
                    return Service(pid: pid, birth: birth, http: response)
                }
                let pair = try await Pair(
                    web: service("web", app.port),
                    sibling: service("sibling", siblingPort)
                )
                for (role, serving) in [("web", pair.web), ("sibling", pair.sibling)] {
                    print(
                        "Detached watch \(role) pid=\(serving.pid) birth=\(serving.birth) instance=\(serving.http.instance) version=\(serving.http.version) requests=\(serving.http.requests)"
                    )
                }
                return pair
            }
            // One pipe preserves the order of the watcher's two streams at the signal boundary.
            let args = [
                "-c", #"exec "$@" 2>&1"#, "wendy-watch", "/usr/bin/env",
                "WENDY_RUN_NO_CLOUD_FALLBACK=1",
                "wendy", "--json", "--device", app.device, "run", "--watch", "--detach", "--prefix",
                app.app,
                "--skip-cloud-registration", "--no-restart",
            ]
            let (before, updated) = try await cli.withProcess(
                executable: "/bin/sh",
                arguments: args,
                timeoutSeconds: 240
            ) { watcher in
                try await waitForCycle(watcher, cycle: 1)
                let before = try await snapshot()
                let firstCycle = try await watcher.stdoutSnapshot()
                try validate(
                    firstCycle,
                    beforeSignal: firstCycle.count,
                    afterSignal: firstCycle.count,
                    cycles: 1
                )
                try replace(path, with: second, original: first)
                try await waitForCycle(watcher, cycle: 2)
                let updated = try await snapshot()
                let boundary = try await Interrupt.send(to: watcher)
                try await boundary.requireStopped(watcher)
                return (before, updated)
            }
            return try await Journey(before: before, updated: updated, afterInterrupt: snapshot())
        }
    }
#endif
