#if os(macOS) || os(Linux)
    import Foundation
    import Testing
    import WendyE2ETesting
    #if os(Linux)
        import Glibc
    #else
        import Darwin
    #endif

    @Suite
    struct ServicePostStartControlTests {
        typealias Hook = ServicePostStart

        @Test func journalScopeOrderAndRelease() throws {
            let labels: Set<String> = ["fast", "group", "slow"]
            func row(
                _ label: String,
                _ phase: String,
                at: Int,
                app: String = "fixture",
                role: String? = nil,
                pid: Int = 8
            ) throws -> Data {
                var bytes = try JSONSerialization.data(withJSONObject: [
                    "label": label, "phase": phase, "at": at, "app": app,
                    "service": role ?? (label == "group" ? "" : label), "pid": pid,
                ])
                bytes.append(10)
                return bytes
            }
            let fast = try row("fast", "entry", at: 50)
            let fastDone = try row("fast", "observed", at: 50)
            for invalid in [
                fast + fast, fastDone, try row("group", "entry", at: 50, role: "fast"),
                try row("fast", "entry", at: 50, app: "other"),
                try fast + row("fast", "observed", at: 50, pid: 9),
                try fast + row("fast", "error", at: 50),
                fast + fastDone + fastDone, try row("alien", "entry", at: 50),
            ] {
                #expect(throws: AppTerminalError.self) {
                    try Hook.observed(invalid, app: "fixture", allowed: labels)
                }
            }
            for (f, g, s, valid) in [
                (50, 70, 100, true), (100, 70, 100, false), (50, 100, 101, false),
                (50, 70, 99, false),
            ] {
                var data = Data()
                for (name, t) in [("fast", f), ("group", g), ("slow", s)] {
                    data += try row(name, "entry", at: t)
                    data += try row(name, "observed", at: t)
                }
                let seen = try Hook.observed(data, app: "fixture", allowed: labels)
                if valid {
                    try Hook.requireRelease(seen, released: 100)
                } else {
                    #expect(throws: AppTerminalError.self) {
                        try Hook.requireRelease(seen, released: 100)
                    }
                }
                #expect(throws: AppTerminalError.self) {
                    try Hook.observed(data, app: "fixture", allowed: ["fast", "group"])
                }
            }
        }

        @Test func releaseCommandRequiresOwnedSlowServiceAndFreshGate() async throws {
            let dir = try scratch()
            defer { try? FileManager.default.removeItem(at: dir) }
            let cli = try await WendyE2ESession.begin(for: .current)
            let started = dir.appendingPathComponent("started")
            let gate = dir.appendingPathComponent("gate")
            try Data("1".utf8).write(to: started)
            let command = try Hook.releaseProgram(
                app: "fixture",
                started: started.path,
                gate: gate.path
            )
            func run(_ app: String, _ role: String) async throws -> WendyE2EShellResult {
                try await cli.run(
                    executable: "/usr/bin/env",
                    arguments: [
                        "WENDY_APP_ID=" + app, "E2E_HTTP_VERSION=" + role, "python3", "-c", command,
                    ],
                    timeoutSeconds: 5
                )
            }
            for (app, role) in [("foreign", "slow"), ("fixture", "fast")] {
                let result = try await run(app, role)
                #expect(
                    result.status.exitCode == 1
                        && result.stderr.contains("unexpected exec identity")
                )
                #expect(!FileManager.default.fileExists(atPath: gate.path))
            }
            let ok = try await run("fixture", "slow")
            try ok.requireSuccess()
            let receipt = try MCPClient.frameObject(Data(ok.stdout.utf8))
            #expect(
                receipt["app"] as? String == "fixture" && receipt["service"] as? String == "slow"
            )
            #expect(
                MCPClient.integer(receipt["started"]) == 1
                    && (MCPClient.integer(receipt["released"]) ?? 0) > 1
            )
            let duplicate = try await run("fixture", "slow")
            #expect(duplicate.status.exitCode == 1 && duplicate.stderr.contains("FileExistsError"))
        }

        private func scratch() throws -> URL {
            let url = FileManager.default.temporaryDirectory.appendingPathComponent(
                UUID().uuidString
            )
            try FileManager.default.createDirectory(at: url, withIntermediateDirectories: false)
            return url
        }

        @Test func foregroundExitPreservesEvidenceOfSurvivingHook() async throws {
            let cli = try await WendyE2ESession.begin(for: .current)
            for clean in [true, false] {
                // Two real foreground programs. One reaps its child on SIGINT, the other leaves it alive.
                let action = clean ? "kill $kid; wait $kid; exit 0" : "exit 0"
                let child = try await cli.withProcess(
                    executable: "/bin/sh",
                    arguments: [
                        "-c", "trap '\(action)' INT; sleep 40 & kid=$!; echo $kid; wait $kid",
                    ],
                    timeoutSeconds: 15
                ) { parent in
                    var line = [UInt8]()
                    while line.last != 10 {
                        guard let next = try await parent.readStdout(deadline: .now + .seconds(3))
                        else { throw AppTerminalError("Missing controlled child PID") }
                        line += next
                    }
                    let child = try #require(
                        Int32(String(decoding: line.dropLast(), as: UTF8.self))
                    )
                    if clean {
                        try await Hook.stop(parent, hookPID: child)
                    } else {
                        await #expect(throws: Hook.ShutdownFailure.survivingDescendant) {
                            try await Hook.stop(parent, hookPID: child)
                        }
                    }
                    return child
                }
                #expect(child > 1 && kill(child, 0) == -1 && errno == ESRCH)
            }
        }

        @Test func realGeneratedHookObservesOnlyFirstHTTPAttempt() async throws {
            let cli = try await WendyE2ESession.begin(for: .current)
            let dir = try scratch()
            defer { try? FileManager.default.removeItem(at: dir) }
            try FileManager.default.copyItem(
                at: HTTPAppFixture.supportDirectory.appendingPathComponent("main.py"),
                to: dir.appendingPathComponent("main.py")
            )
            let binary = try await Hook.compileHook(cli, directory: dir)
            let journal = dir.appendingPathComponent("journal")
            try Data().write(to: journal)
            let fast = Int.random(in: 20000..<26000)
            let slow = Int.random(in: 26000..<32000)
            try Hook.configure(
                project: dir,
                app: "fixture",
                fast: fast,
                slow: slow,
                hook: binary,
                journal: journal
            )
            let config = try #require(
                JSONSerialization.jsonObject(
                    with: Data(contentsOf: dir.appendingPathComponent("wendy.json"))
                ) as? [String: Any]
            )
            let services = try #require(config["services"] as? [String: [String: Any]])
            #expect(services["fast"]?["dependsOn"] as? [String] == ["slow"])
            func command(_ role: String, _ port: Int) throws -> String {
                let service = try #require(services[role])
                let ready = try #require(service["readiness"] as? [String: Any])
                #expect(ready["tcpSocket"] as? [String: Int] == ["port": port])
                let actions = try #require(service["hooks"] as? [String: [String: String]])
                let raw = try #require(actions["postStart"]?["cli"])
                return raw.replacingOccurrences(of: "\u{24}{WENDY_APP_ID}", with: "fixture")
                    .replacingOccurrences(of: "\u{24}{WENDY_SERVICE_NAME}", with: role)
            }
            let premature = try await cli.run(
                executable: "/bin/sh",
                arguments: ["-c", try command("slow", slow)],
                timeoutSeconds: 6
            )
            #expect(premature.status.exitCode == 1)
            let first = try Hook.journal(journal)
            let rows = try first.split(separator: 10).map {
                try JSONDecoder().decode(Hook.Event.self, from: Data($0)).phase
            }
            #expect(rows == ["entry", "error"])
            try Data().write(to: journal)
            let fastCommand = try command("fast", fast)
            let serverArgs = [
                "WENDY_APP_ID=fixture", "E2E_HTTP_VERSION=fast", "E2E_HTTP_PORT=\(fast)", "python3",
                "-u", dir.appendingPathComponent("main.py").path,
            ]
            try await cli.withProcess(
                executable: "/usr/bin/env",
                arguments: serverArgs,
                timeoutSeconds: 15
            ) { _ in
                _ = try await HTTPAppFixture.managedServiceResponse(cli, port: fast)
                try await cli.withProcess(
                    executable: "/bin/sh",
                    arguments: ["-c", fastCommand],
                    timeoutSeconds: 9
                ) { proc in
                    let (_, rows) = try await Hook.wait(
                        proc,
                        app: "fixture",
                        journal: journal,
                        labels: ["fast"],
                        seconds: 4
                    )
                    let direct = try await HTTPAppFixture.managedServiceResponse(cli, port: fast)
                    try Hook.match(rows["fast"], direct: direct, app: "fixture", role: "fast")
                    for (app, role, instance, count) in [
                        ("other", "fast", direct.instance, 99),
                        ("fixture", "slow", direct.instance, 99),
                        ("fixture", "fast", UUID().uuidString, 99),
                        ("fixture", "fast", direct.instance, 1),
                    ] {
                        #expect(throws: AppTerminalError.self) {
                            try Hook.match(
                                rows["fast"],
                                direct: .init(
                                    app: app,
                                    instance: instance,
                                    version: role,
                                    requests: count,
                                    burstBytesPerStream: 0
                                ),
                                app: "fixture",
                                role: "fast"
                            )
                        }
                    }
                }
            }
        }
    }
#endif
