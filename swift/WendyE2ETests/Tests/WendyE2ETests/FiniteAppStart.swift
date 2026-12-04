#if os(Linux) || os(macOS)
    import Foundation
    import WendyE2ETesting

    enum FiniteAppStart {
        static let payload = """
            import os, sys
            app = os.environ["WENDY_APP_ID"]
            print("stdout " + app)
            print("stderr " + app, file=sys.stderr)
            raise SystemExit(23)

            """
        static func subscription(for container: String) -> [String] {
            HTTPAppFixture.managedContainerd + ["events"]
                + ["/containers/create", "/tasks/exit"].map {
                    "namespace==default,topic==\"\($0)\",event.id==\(container)"
                }
        }

        /// ctr writes one timestamped namespace, topic and JSON object per line.
        struct Lines {
            private var pending = [UInt8]()
            mutating func append(_ bytes: [UInt8]) { pending.append(contentsOf: bytes) }
            mutating func pop() throws -> String? {
                guard let end = pending.firstIndex(of: 10) else { return nil }
                guard let line = String(bytes: pending[..<end], encoding: .utf8) else {
                    throw AppTerminalError("Invalid UTF-8 in ctr event")
                }
                pending.removeFirst(end + 1)
                return line
            }

            mutating func next(
                _ observer: WendyE2ELiveProcess,
                topic: String,
                container: String,
                deadline: ContinuousClock.Instant
            ) async throws -> Event {
                while true {
                    if let line = try pop() {
                        return try Event(line: line, topic: topic, container: container)
                    }
                    guard let chunk = try await observer.readStdout(deadline: deadline) else {
                        throw AppTerminalError("ctr events closed before " + topic)
                    }
                    append(chunk)
                }
            }
        }

        struct Event {
            let pid: Int?
            let exitCode: Int?

            init(line: String, topic: String, container: String) throws {
                guard let start = line.range(of: " {"),
                    line[..<start.lowerBound].split(whereSeparator: \.isWhitespace).suffix(2) == [
                        "default", Substring(topic),
                    ],
                    let fields = try JSONSerialization.jsonObject(
                        with: Data(line[line.index(after: start.lowerBound)...].utf8)
                    ) as? [String: Any],
                    fields["id"] as? String == container
                else {
                    throw AppTerminalError("Unexpected ctr event for " + topic + " " + container)
                }
                if topic == "/tasks/exit" {
                    guard fields["container_id"] as? String == container,
                        let pid = fields["pid"] as? NSNumber,
                        let status = fields["exit_status"] as? NSNumber,
                        !["f", "d", "c"].contains(String(cString: pid.objCType)), pid.intValue > 1,
                        !["f", "d", "c"].contains(String(cString: status.objCType)),
                        status.intValue == 23
                    else { throw AppTerminalError("Expected init task exit 23 for " + container) }
                    self.pid = pid.intValue
                    self.exitCode = status.intValue
                } else {
                    pid = nil
                    exitCode = nil
                }
            }
        }

        static func stopped(_ data: Data, app: String, afterExit: Bool) throws {
            guard let entries = try JSONSerialization.jsonObject(with: data) as? [[String: Any]]
            else { throw AppTerminalError("Invalid app inventory") }
            let rows = entries.filter { $0["name"] as? String == app }
            guard rows.count == 1, rows[0]["runningState"] as? String == "STOPPED",
                let services = rows[0]["services"] as? [[String: Any]], services.count == 1,
                services[0]["name"] as? String == "web",
                services[0]["runningState"] as? String == "STOPPED"
            else { throw AppTerminalError("Expected one stopped web service for " + app) }
            if afterExit {
                guard rows[0]["exitCode"] as? Int == 23,
                    rows[0]["terminationReason"] as? String == "crashed"
                else { throw AppTerminalError("Inventory did not record the init task crash") }
            } else {
                guard rows[0]["exitCode"] == nil, rows[0]["terminationReason"] == nil
                else { throw AppTerminalError("New app already has a termination record") }
            }
        }

        static func checkStart(stdout: String, stderr: String, app: HTTPAppFixture) throws {
            struct Result: Decodable {
                let app, action, status, terminationReason: String
                let exitCode: Int
                let detached: Bool?
            }
            let result = try JSONDecoder().decode(Result.self, from: Data(stdout.utf8))
            guard result.app == app.app, result.action == "start", result.status == "stopped",
                result.detached != true, result.exitCode == 23,
                result.terminationReason == "crashed"
            else { throw AppTerminalError("Unexpected attached start result") }
            var diagnostics = stderr.components(separatedBy: "\n")
            for marker in ["stdout " + app.app, "stderr " + app.app] {
                guard let index = diagnostics.firstIndex(of: marker) else {
                    throw AppTerminalError("Missing attached start output " + marker)
                }
                diagnostics.remove(at: index)
            }
            guard app.inventoryDiagnosticIsAllowed(diagnostics.joined(separator: "\n")) else {
                throw AppTerminalError("Unexpected attached start stderr")
            }
        }

        static func prepare(_ project: URL, app: String) throws {
            let manifest = ["appId": app, "version": "1.0.0", "language": "python"]
            try JSONEncoder().encode(manifest).write(
                to: project.appendingPathComponent("wendy.json"),
                options: .atomic
            )
            let path = project.appendingPathComponent("compose.yml")
            guard
                var compose = try JSONSerialization.jsonObject(with: Data(contentsOf: path))
                    as? [String: Any],
                var services = compose["services"] as? [String: [String: Any]],
                var web = services["web"]
            else { throw AppTerminalError("Missing web service in prebuilt Compose fixture") }
            web["command"] = ["python3", "-u", "-c", payload]
            services["web"] = web
            compose["services"] = services
            try JSONSerialization.data(
                withJSONObject: compose,
                options: [.sortedKeys, .withoutEscapingSlashes]
            ).write(to: path, options: .atomic)
        }

        static func run(_ cli: WendyE2ESession, app: HTTPAppFixture) async throws {
            guard let work = cli.workingDirectory else {
                throw AppTerminalError("Missing scenario working directory")
            }
            let project = URL(fileURLWithPath: work).appendingPathComponent(app.app)
            try prepare(project, app: app.app)
            let container = app.app + "_web"
            let command = [
                "WENDY_RUN_NO_CLOUD_FALLBACK=1", "wendy", "--json", "--device", app.device,
            ]
            @Sendable func wendy(_ args: [String], timeout: Int) async throws -> WendyE2EShellResult
            {
                let result = try await cli.run(
                    executable: "/usr/bin/env",
                    arguments: command + args,
                    timeoutSeconds: timeout,
                    requireUTF8: true
                )
                try result.requireSuccess()
                return result
            }
            @Sendable func inventory(afterExit: Bool) async throws {
                let listing = try await wendy(["device", "apps", "list"], timeout: 10)
                try stopped(Data(listing.stdout.utf8), app: app.app, afterExit: afterExit)
            }
            try await cli.withProcess(
                executable: "/usr/bin/env",
                arguments: subscription(for: container),
                timeoutSeconds: 125
            ) { observer in
                var events = Lines()
                _ = try await wendy(
                    [
                        "run", "--prefix", app.app, "--skip-cloud-registration", "--deploy",
                        "--no-restart",
                    ],
                    timeout: 60
                )
                _ = try await events.next(
                    observer,
                    topic: "/containers/create",
                    container: container,
                    deadline: .now.advanced(by: .seconds(5))
                )
                try await inventory(afterExit: false)
                let start = try await wendy(["device", "apps", "start", app.app], timeout: 30)
                try checkStart(stdout: start.stdout, stderr: start.stderr, app: app)
                _ = try await events.next(
                    observer,
                    topic: "/tasks/exit",
                    container: container,
                    deadline: .now.advanced(by: .seconds(5))
                )
                // Signal the still-live subscription. Its owner also reaps it on every thrown path.
                try await observer.signal(15, deadline: .now.advanced(by: .seconds(3)))
                let exit = try await observer.wait(deadline: .now.advanced(by: .seconds(5)))
                guard !exit.timedOut, exit.signal == 15 || exit.isSuccess else {
                    throw AppTerminalError("Unexpected ctr shutdown")
                }
            }
            try await inventory(afterExit: true)
        }
    }
#endif
