#if os(macOS) || os(Linux)
    import Foundation
    import Testing
    import WendyE2ETesting

    enum MCPCompanion {
        static func prepare(_ cli: WendyE2ESession, app: String, wheelhouse: String) async throws {
            let fm = FileManager.default
            let support = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
                .deletingLastPathComponent().deletingLastPathComponent().appendingPathComponent(
                    "Support"
                )
            let example = support.deletingLastPathComponent().deletingLastPathComponent()
                .deletingLastPathComponent().appendingPathComponent("Examples/RobotCompanion")
            let project = URL(fileURLWithPath: try #require(cli.workingDirectory))
                .appendingPathComponent(app)
            var config = try #require(
                try JSONSerialization.jsonObject(
                    with: Data(contentsOf: example.appendingPathComponent("wendy.json"))
                ) as? [String: Any]
            )
            let expected: [[String: Any]] = [
                ["type": "network", "mode": "host"], ["type": "mcp", "port": 8091],
            ]
            try #require((config["entitlements"] as? NSArray)?.isEqual(to: expected) == true)
            config["appId"] = app
            try fm.createDirectory(at: project, withIntermediateDirectories: false)
            try JSONSerialization.data(withJSONObject: config).write(
                to: project.appendingPathComponent("wendy.json"),
                options: .withoutOverwriting
            )
            try fm.copyItem(
                at: example.appendingPathComponent("main.py"),
                to: project.appendingPathComponent("main.py")
            )
            for file in ["Dockerfile", "requirements.lock"] {
                try fm.copyItem(
                    at: support.appendingPathComponent("RobotCompanion/" + file),
                    to: project.appendingPathComponent(file)
                )
            }
            let lock = try String(
                contentsOf: project.appendingPathComponent("requirements.lock"),
                encoding: .utf8
            )
            var hashes = Set(
                lock.components(separatedBy: .newlines).compactMap { line -> String? in
                    guard let suffix = line.range(of: "--hash=sha256:") else { return nil }
                    let digest = String(line[suffix.upperBound...])
                    return digest.count == 64 && digest.allSatisfy(\.isHexDigit) ? digest : nil
                }
            )
            try #require(!hashes.isEmpty && wheelhouse.hasPrefix("/"))
            let source = URL(fileURLWithPath: wheelhouse)
            let info = try source.resourceValues(forKeys: [.isDirectoryKey, .isSymbolicLinkKey])
            try #require(info.isDirectory == true && info.isSymbolicLink != true)
            let destination = project.appendingPathComponent("wheels")
            try fm.createDirectory(at: destination, withIntermediateDirectories: false)
            for file in try fm.contentsOfDirectory(
                at: source,
                includingPropertiesForKeys: [.isRegularFileKey, .isSymbolicLinkKey]
            ) {
                let info = try file.resourceValues(forKeys: [.isRegularFileKey, .isSymbolicLinkKey])
                try #require(
                    info.isRegularFile == true && info.isSymbolicLink != true
                        && file.pathExtension == "whl"
                )
                let copy = destination.appendingPathComponent(file.lastPathComponent)
                try fm.copyItem(at: file, to: copy)
                let result = try await cli.run(
                    executable: "sha256sum",
                    arguments: [copy.path],
                    timeoutSeconds: 12
                )
                try result.requireSuccess()
                let hash = try #require(result.stdout.split(separator: " ").first)
                try #require(
                    hashes.remove(String(hash)) != nil,
                    "Unexpected wheel: \(file.lastPathComponent)"
                )
            }
            try #require(hashes.isEmpty)
        }

        struct Listener: Equatable {
            let app: String
            let task: Int
            let birth: Int
            let listener: Int
            var fields: [String: Any] {
                ["app": app, "task": task, "birth": birth, "listener": listener, "port": 8091]
            }
        }

        static func output(
            _ cli: WendyE2ESession,
            _ executable: String,
            _ arguments: [String]
        ) async throws -> String {
            let result = try await cli.run(
                executable: executable,
                arguments: arguments,
                timeoutSeconds: 12
            )
            try result.requireSuccess()
            return result.stdout
        }

        static func listener(_ cli: WendyE2ESession, app: String) async throws -> Listener {
            let info = try FirstAppFixture.object(
                try await output(cli, "ctr", ["-n", "default", "containers", "info", app])
            )
            let labels = try #require(info["Labels"] as? [String: String])
            try #require(
                info["ID"] as? String == app && labels["sh.wendy/app.id"] == app
                    && labels["sh.wendy/mcp.port"] == "8091"
            )
            let tasks = try await output(cli, "ctr", ["-n", "default", "tasks", "ls"])
            let rows = tasks.split(separator: "\n").map { $0.split(whereSeparator: \.isWhitespace) }
                .filter { $0.first == Substring(app) }
            try #require(rows.count == 1 && rows[0].count == 3 && rows[0][2] == "RUNNING")
            let task = try #require(Int(rows[0][1]))
            let socket = try await output(cli, "ss", ["-H", "-ltnp", "sport = :8091"])
            let columns = socket.split(whereSeparator: \.isWhitespace)
            try #require(
                socket.split(separator: "\n").count == 1 && columns.count >= 5
                    && columns[3] == "127.0.0.1:8091"
            )
            let matches = socket.matches(of: /pid=([0-9]+),/)
            try #require(matches.count == 1)
            let listener = try #require(Int(matches[0].output.1))
            var pid = listener
            var seen = Set<Int>()
            while pid > 1, seen.insert(pid).inserted {
                let stat = try String(contentsOfFile: "/proc/\(pid)/stat", encoding: .utf8)
                let end = try #require(stat.lastIndex(of: ")"))
                let fields = stat[stat.index(after: end)...].split(separator: " ")
                try #require(fields.count > 19)
                if pid == task {
                    return Listener(
                        app: app,
                        task: task,
                        birth: try #require(Int(fields[19])),
                        listener: listener
                    )
                }
                pid = try #require(Int(fields[1]))
            }
            throw MCPFailure("Listener \(listener) does not belong to task \(task)")
        }

        // RobotCompanion serves stateless Streamable HTTP on its own loopback listener.
        static func directStatus(_ cli: WendyE2ESession) async throws -> [String: Any] {
            func post(_ frame: [String: Any]) async throws -> String {
                let body = try JSONSerialization.data(
                    withJSONObject: frame.merging(["jsonrpc": "2.0"]) { _, rhs in rhs }
                )
                return try await output(
                    cli,
                    "curl",
                    [
                        "--noproxy", "*", "--silent", "--show-error", "--fail", "--max-time", "8",
                        "-H", "Content-Type: application/json", "-H",
                        "Accept: application/json, text/event-stream",
                        "-H", "MCP-Protocol-Version: 2025-06-18", "--data-binary",
                        String(decoding: body, as: UTF8.self), "http://127.0.0.1:8091/",
                    ]
                )
            }
            func response(_ text: String, id: Int) throws -> [String: Any] {
                let lines = text.components(separatedBy: .newlines).filter { $0.hasPrefix("data:") }
                let json: String
                if lines.isEmpty {
                    json = text
                } else {
                    // A stream may begin with an empty SSE priming event.
                    let payloads = lines.map {
                        String($0.dropFirst(5)).trimmingCharacters(in: .whitespaces)
                    }.filter { !$0.isEmpty }
                    try #require(payloads.count == 1)
                    json = payloads[0]
                }
                let frame = try MCPClient.frameObject(Data(json.utf8))
                try #require(
                    frame["jsonrpc"] as? String == "2.0" && MCPClient.integer(frame["id"]) == id
                        && frame["error"] == nil
                )
                return try #require(frame["result"] as? [String: Any])
            }
            let initReply = try response(
                try await post([
                    "id": 1, "method": "initialize", "params": MCPClient.initializeParams,
                ]),
                id: 1
            )
            try #require(initReply["protocolVersion"] as? String == "2025-06-18")
            _ = try await post(["method": "notifications/initialized"])
            let reply = try response(
                try await post([
                    "id": 2, "method": "tools/call",
                    "params": ["name": "get_status", "arguments": [:]],
                ]),
                id: 2
            )
            if let flag = reply["isError"] { try #require(MCPClient.boolean(flag) == false) }
            let content = try #require(reply["content"] as? [[String: Any]])
            let text = try #require(content.first?["text"] as? String)
            return try MCPClient.frameObject(Data(text.utf8))
        }
    }
#endif
