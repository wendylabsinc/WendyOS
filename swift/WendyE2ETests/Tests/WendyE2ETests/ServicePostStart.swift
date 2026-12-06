#if os(macOS) || os(Linux)
    import Foundation
    import WendyE2ETesting
    #if os(Linux)
        import Glibc
    #else
        import Darwin
    #endif

    enum ServicePostStart {
        struct Event: Decodable {
            let phase, label, app, service: String
            let pid: Int32
            let at: UInt64
            let entryTicks: UInt64?
            let taskTable: String?
            let births: [String: UInt64]?
            let http: HTTPAppFixture.Response?
        }

        static func observed(
            _ data: Data,
            app: String,
            allowed: Set<String>
        ) throws -> [String: Event] {
            var entries = [String: Event]()
            var result = [String: Event]()
            for line in data.split(separator: 10) {
                let item = try JSONDecoder().decode(Event.self, from: Data(line))
                let label = item.label
                guard allowed.contains(label), item.app == app,
                    item.service == (label == "group" ? "" : label),
                    item.pid > 1, item.at > 0
                else { throw AppTerminalError("Unexpected postStart hook scope") }
                switch item.phase {
                case "entry" where entries[label] == nil: entries[label] = item
                case "observed"
                where result[label] == nil && entries[label]?.pid == item.pid
                    && entries[label]?.at == item.at
                    && entries[label]?.entryTicks == item.entryTicks:
                    result[label] = item
                default:
                    throw AppTerminalError(
                        "Failed, out-of-order or duplicate \(label) hook: \(String(decoding: line, as: UTF8.self))"
                    )
                }
            }
            return result
        }

        static func journal(_ url: URL) throws -> Data {
            let file = try FileHandle(forReadingFrom: url)
            defer { try? file.close() }
            guard flock(file.fileDescriptor, LOCK_SH) == 0 else {
                throw AppTerminalError("Could not lock hook journal")
            }
            return try file.readToEnd() ?? Data()
        }

        static func wait(
            _ process: WendyE2ELiveProcess,
            app: String,
            journal url: URL,
            labels: Set<String>,
            seconds: Int
        )
            async throws -> (Data, [String: Event])
        {
            let deadline = ContinuousClock.now.advanced(by: .seconds(seconds))
            let pid = await process.pid
            while ContinuousClock.now < deadline {
                guard pid > 1, kill(pid, 0) == 0 else {
                    throw AppTerminalError("Attached run exited before \(labels)")
                }
                let bytes = try journal(url)
                let result = try observed(bytes, app: app, allowed: labels)
                if Set(result.keys) == labels { return (bytes, result) }
                try await Task.sleep(for: .milliseconds(50))
            }
            throw AppTerminalError(
                "Timed out waiting for \(labels): \(String(decoding: try journal(url), as: UTF8.self))"
            )
        }

        static func match(
            _ event: Event?,
            direct: HTTPAppFixture.Response,
            app: String,
            role: String
        ) throws {
            guard let report = event?.http, report.app == app, direct.app == app,
                report.version == role, direct.version == role,
                let id = UUID(uuidString: report.instance), id == UUID(uuidString: direct.instance),
                report.requests > 0, direct.requests > report.requests
            else { throw AppTerminalError("Hook and direct HTTP observations differ for " + role) }
        }

        static func requireRelease(_ ready: [String: Event], released: UInt64) throws {
            guard let fast = ready["fast"], let group = ready["group"], let slow = ready["slow"],
                max(fast.at, group.at) < released, released <= slow.at
            else { throw AppTerminalError("Service hook entered on the wrong side of release") }
        }

        enum ShutdownFailure: Error, Equatable { case survivingDescendant, indeterminate }

        static func stop(_ process: WendyE2ELiveProcess, hookPID: Int32) async throws {
            let pid = await process.pid
            guard pid > 1, hookPID > 1, getpgid(hookPID) == pid else {
                throw AppTerminalError("Foreground hook left the attached CLI group")
            }
            try await process.signal(SIGINT, deadline: .now + .seconds(3))
            let exit = try await process.wait(deadline: .now + .seconds(30))
            guard exit.isSuccess else { throw AppTerminalError("Attached run failed after SIGINT: \(exit)") }
            switch exit.descendantCleanupRequiredAfterLeaderInterrupt {
            case false: break
            case true: throw ShutdownFailure.survivingDescendant
            case nil: throw ShutdownFailure.indeterminate
            }
            guard kill(-pid, 0) == -1, errno == ESRCH else {
                throw AppTerminalError("Attached CLI left a process group member")
            }
        }

        static func releaseProgram(
            app: String,
            started: String = "/tmp/e2e-hook-started",
            gate: String = "/tmp/e2e-hook-release"
        ) throws -> String {
            func literal(_ string: String) throws -> String {
                String(decoding: try JSONEncoder().encode(string), as: UTF8.self)
                    .replacingOccurrences(of: "\\/", with: "/")
            }
            // This payload runs inside the selected slow service, using its own filesystem and environment.
            return """
                import json, os, time
                from pathlib import Path
                if os.environ['WENDY_APP_ID'] != \(try literal(app)) or os.environ['E2E_HTTP_VERSION'] != 'slow':
                    raise RuntimeError('unexpected exec identity')
                start = int(Path(\(try literal(started))).read_text())
                stamp = time.monotonic_ns()
                with open(\(try literal(gate)), 'x'):
                    print(json.dumps(dict(app=os.environ['WENDY_APP_ID'], service='slow', started=start, released=stamp)))
                """
        }

        static func release(_ cli: WendyE2ESession, app: String) async throws -> UInt64 {
            var timestamp: UInt64?
            try await withMCP(cli) { mcp, _ in
                try await mcp.connect(HTTPAppFixture.managedSelector)
                let exec = try await mcp.object(
                    "container_exec",
                    [
                        "app_name": app + "_slow",
                        "command": ["python3", "-c", try releaseProgram(app: app)],
                        "timeout_seconds": 10,
                    ]
                )
                guard MCPClient.integer(exec["exit_code"]) == 0,
                    MCPClient.boolean(exec["truncated"]) == false,
                    exec["stderr"] as? String == "", let body = exec["stdout"] as? String
                else { throw AppTerminalError("Failed slow service release") }
                let receipt = try MCPClient.frameObject(Data(body.utf8))
                guard receipt["app"] as? String == app, receipt["service"] as? String == "slow",
                    let started = MCPClient.integer(receipt["started"]),
                    let released = MCPClient.integer(receipt["released"]),
                    started > 0, released > started, released - started < 120_000_000_000
                else { throw AppTerminalError("Unexpected slow service release receipt") }
                guard try await mcp.text("device_disconnect") == "disconnected" else {
                    throw AppTerminalError("MCP disconnect failed")
                }
                print("Container exec release: " + body)
                timestamp = UInt64(released)
            }
            guard let timestamp else { throw AppTerminalError("Missing release timestamp") }
            return timestamp
        }
    }
#endif
