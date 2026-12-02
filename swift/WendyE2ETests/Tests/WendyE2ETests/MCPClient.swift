#if os(macOS) || os(Linux)
    import CoreFoundation
    import Foundation
    import Testing
    import WendyE2ETesting

    struct MCPFailure: Error, CustomStringConvertible {
        let description: String
        init(_ message: String) { description = message }
    }

    /// A sequential newline-delimited JSON-RPC client. Process ownership belongs to the session.
    final class MCPClient {
        let stream: WendyE2ELiveProcess
        let trace: FileHandle?
        private let rawStdout: FileHandle?
        private let stderrDrain: Task<Void, any Error>?
        private var buffer = Data()
        private var requestID = 0
        private var listChanges = 0
        private let maxFrame = 2 * 1024 * 1024
        static var initializeParams: [String: Any] {
            [
                "protocolVersion": "2025-06-18", "capabilities": [:],
                "clientInfo": ["name": "wendy-e2e", "version": "1"],
            ]
        }

        init(
            stream: WendyE2ELiveProcess,
            trace: FileHandle?,
            rawStdout: FileHandle? = nil,
            rawStderr: FileHandle? = nil
        ) {
            stderrDrain = rawStderr.map { file in
                Task.detached {
                    do {
                        while !Task.isCancelled {
                            let pending = try await stream.consumeReadyStderr()
                            if !pending.isEmpty { try file.write(contentsOf: pending) }
                            do {
                                try await Task.sleep(for: .milliseconds(10))
                            } catch is CancellationError { break }
                        }
                        // Join after EOF/reap to capture the final bytes.
                        let tail = try await stream.consumeReadyStderr()
                        if !tail.isEmpty { try file.write(contentsOf: tail) }
                    } catch let failure {
                        // Wake any request blocked on stdout if its evidence sink fails.
                        do { try await stream.cleanup() } catch {
                            throw MCPFailure("MCP stderr capture: \(failure); cleanup: \(error)")
                        }
                        throw failure
                    }
                }
            }
            self.rawStdout = rawStdout
            self.stream = stream
            self.trace = trace
        }

        static func environment(_ cli: WendyE2ESession) throws -> [String: String] {
            let home = try #require(cli.env["HOME"])
            try #require(home.hasPrefix("/") && cli.workingDirectory?.hasPrefix(home + "/") == true)
            try #require(cli.env["WENDY_CONFIG_DIR"] == home + "/.wendy")
            let inheritedPath = ProcessInfo.processInfo.environment["PATH"] ?? "/usr/bin:/bin"
            var env = cli.env.filter {
                ["HOME", "TMPDIR", "WENDY_CONFIG_DIR", "GOCOVERDIR"].contains($0.key)
            }
            env["PATH"] = (cli.env["PATH"] ?? inheritedPath).replacingOccurrences(
                of: "$PATH",
                with: inheritedPath
            )
            env["WENDY_ANALYTICS"] = "false"
            env["WENDY_SECRET_STORE"] = "file"
            env["WENDY_NO_UPDATE_CHECK"] = "1"
            env["WENDY_RUN_NO_CLOUD_FALLBACK"] = "1"
            env["CI"] = "1"
            return env
        }

        static func boolean(_ value: Any?) -> Bool? {
            guard let n = value as? NSNumber, CFGetTypeID(n) == CFBooleanGetTypeID() else {
                return nil
            }
            return n.boolValue
        }

        static func integer(_ value: Any?) -> Int? {
            guard let n = value as? NSNumber, CFGetTypeID(n) != CFBooleanGetTypeID(),
                !["f", "d"].contains(String(cString: n.objCType))
            else { return nil }
            return Int(n.stringValue)
        }

        /// Foundation also accepts wide encodings and trailing commas. Stdio MCP uses UTF-8 JSON.
        static func frameObject(_ data: Data) throws -> [String: Any] {
            guard !data.contains(0), String(validating: data, as: UTF8.self) != nil else {
                throw MCPFailure("MCP frame is not UTF-8 JSON")
            }
            var quoted = false
            var escaped = false
            var last: UInt8?
            for byte in data {
                if quoted {
                    if byte < 0x20 { throw MCPFailure("Raw control byte in JSON string") }
                    if escaped {
                        escaped = false
                    } else if byte == 0x5c {
                        escaped = true
                    } else if byte == 0x22 {
                        quoted = false
                    }
                } else {
                    switch byte {
                    case 9, 10, 13, 32: continue
                    case 0x22: quoted = true
                    case 0x5d, 0x7d:
                        if last == 0x2c { throw MCPFailure("Trailing comma in MCP frame") }
                    default: break
                    }
                    last = byte
                }
            }
            guard let object = try JSONSerialization.jsonObject(with: data) as? [String: Any] else {
                throw MCPFailure("Expected MCP JSON object")
            }
            return object
        }

        func record(_ direction: String, _ value: Any) throws {
            if let trace {
                var data = try JSONSerialization.data(withJSONObject: [direction, value])
                data.append(10)
                try trace.write(contentsOf: data)
            }
        }

        deinit { stderrDrain?.cancel() }

        /// On an early error, preserve bytes the bounded live pipe already holds.
        func closeCapture() async throws {
            stderrDrain?.cancel()
            let drain = await stderrDrain?.result
            if let rawStdout {
                let pending = try await stream.stdoutSnapshot()
                if !pending.isEmpty { try rawStdout.write(contentsOf: pending) }
            }
            try drain?.get()
        }

        private func send(_ fields: [String: Any], until: ContinuousClock.Instant) async throws {
            var frame = fields
            frame["jsonrpc"] = "2.0"
            var data = try JSONSerialization.data(withJSONObject: frame)
            data.append(10)
            try await stream.write(Array(data), deadline: until)
            try record("send", frame)
        }

        private func next(
            until: ContinuousClock.Instant,
            pendingOnly: Bool = false
        ) async throws -> [String: Any]? {
            while ContinuousClock.now < until {
                if let lf = buffer.firstIndex(of: 10) {
                    guard buffer.distance(from: buffer.startIndex, to: lf) < maxFrame else {
                        throw MCPFailure("Oversized MCP frame")
                    }
                    let line = Data(buffer[..<lf])
                    buffer.removeSubrange(...lf)
                    let frame = try Self.frameObject(line)
                    try record("receive", frame)
                    return frame
                }
                guard buffer.count < maxFrame else {
                    throw MCPFailure("Unterminated MCP frame exceeds 2 MiB")
                }
                let chunk: Data
                if pendingOnly && buffer.isEmpty {
                    let pending = try await stream.consumeReadyStdout()
                    guard !pending.isEmpty else { return nil }
                    chunk = Data(pending)
                } else {
                    chunk = Data(try await stream.readStdout(deadline: until) ?? [])
                }
                if chunk.isEmpty {
                    guard buffer.isEmpty else {
                        throw MCPFailure("MCP stdout closed in the middle of a frame")
                    }
                    if pendingOnly { throw MCPFailure("MCP stdout closed between requests") }
                    return nil
                }
                try rawStdout?.write(contentsOf: chunk)
                buffer.append(chunk)
            }
            throw MCPFailure("MCP frame deadline exceeded")
        }

        private func notification(_ frame: [String: Any]) -> Bool {
            guard frame["jsonrpc"] as? String == "2.0", frame["id"] == nil,
                let method = frame["method"] as? String, frame["error"] == nil,
                frame["result"] == nil
            else { return false }
            if method == "notifications/tools/list_changed" { listChanges += 1 }
            return true
        }

        func watermark() async throws -> Int {
            let until = ContinuousClock.now + .seconds(5)
            while let frame = try await next(until: until, pendingOnly: true) {
                guard notification(frame) else {
                    throw MCPFailure("Unexpected queued MCP response: \(frame)")
                }
            }
            return listChanges
        }

        func request(
            _ method: String,
            _ params: [String: Any],
            timeout: Int = 30,
            errorCode: Int? = nil
        ) async throws -> [String: Any] {
            requestID += 1
            let until = ContinuousClock.now + .seconds(timeout)
            try await send(["id": requestID, "method": method, "params": params], until: until)
            while let frame = try await next(until: until) {
                if notification(frame) { continue }
                guard frame["jsonrpc"] as? String == "2.0", Self.integer(frame["id"]) == requestID
                else {
                    throw MCPFailure("Unexpected reply to \(method) id \(requestID): \(frame)")
                }
                if let errorCode {
                    guard frame["result"] == nil, let error = frame["error"] as? [String: Any],
                        Self.integer(error["code"]) == errorCode, error["message"] is String
                    else { throw MCPFailure("Expected RPC error \(errorCode): \(frame)") }
                    return error
                }
                guard frame["error"] == nil, let result = frame["result"] as? [String: Any] else {
                    throw MCPFailure("Invalid result for \(method): \(frame)")
                }
                return result
            }
            throw MCPFailure("EOF waiting for \(method) id \(requestID)")
        }

        func initialize() async throws -> [String: Any] {
            let reply = try await request("initialize", Self.initializeParams)
            try #require(reply["protocolVersion"] as? String == "2025-06-18")
            try #require((reply["serverInfo"] as? [String: Any])?["name"] as? String == "wendy")
            try await send(["method": "notifications/initialized"], until: .now + .seconds(5))
            return reply
        }

        func finish() async throws {
            let until = ContinuousClock.now + .seconds(8)
            try await stream.closeStdin()
            while let frame = try await next(until: until) {
                guard notification(frame) else {
                    throw MCPFailure("Unexpected response after stdin EOF: \(frame)")
                }
            }
            let exit = try await stream.wait(deadline: until)
            try #require(
                exit.code == 0 && exit.signal == 0 && !exit.timedOut,
                "MCP process exit: \(exit)"
            )
        }

        private func call(
            _ name: String,
            _ args: [String: Any],
            error: String?,
            timeout: Int
        ) async throws -> Any {
            let reply = try await request(
                "tools/call",
                ["name": name, "arguments": args],
                timeout: timeout
            )
            let failed: Bool
            if let flag = reply["isError"] {
                guard let value = flag as? NSNumber, CFGetTypeID(value) == CFBooleanGetTypeID()
                else {
                    throw MCPFailure("Invalid isError flag in \(name): \(flag)")
                }
                failed = value.boolValue
            } else {
                failed = false
            }
            guard failed == (error != nil) else {
                throw MCPFailure("Unexpected \(name) result: \(reply)")
            }
            if let error {
                let code = (reply["structuredContent"] as? [String: Any])?["error_code"] as? String
                guard code == error else {
                    throw MCPFailure("Expected \(name) error \(error): \(reply)")
                }
            }
            if let structured = reply["structuredContent"] { return structured }
            let content = try #require(reply["content"] as? [[String: Any]])
            return try #require(content.first?["text"] as? String)
        }

        func object(
            _ name: String,
            _ args: [String: Any] = [:],
            error: String? = nil,
            timeout: Int = 30
        ) async throws -> [String: Any] {
            let result = try await call(name, args, error: error, timeout: timeout)
            guard let object = result as? [String: Any] else {
                throw MCPFailure("Expected object from \(name)")
            }
            return object
        }

        /// The app-provided proxy can return its JSON object inside an MCP text block.
        func appObject(_ name: String, _ args: [String: Any] = [:]) async throws -> [String: Any] {
            let result = try await call(name, args, error: nil, timeout: 30)
            if let text = result as? String { return try Self.frameObject(Data(text.utf8)) }
            return try #require(result as? [String: Any])
        }

        func text(
            _ name: String,
            _ args: [String: Any] = [:],
            timeout: Int = 30
        ) async throws -> String {
            let result = try await call(name, args, error: nil, timeout: timeout)
            return try #require(result as? String)
        }

        func catalog(
            prefix: String,
            present: Bool,
            after boundary: Int? = nil,
            core: Set<String>? = nil
        ) async throws -> [String: [String: Any]] {
            let until = ContinuousClock.now + .seconds(25)
            let expected = present ? Set([prefix + "get_status", prefix + "set_message"]) : []
            repeat {
                let listing = try await request("tools/list", [:], timeout: 5)
                try #require(listing["nextCursor"] == nil || listing["nextCursor"] as? String == "")
                let tools = try #require(listing["tools"] as? [[String: Any]])
                var catalog: [String: [String: Any]] = [:]
                for tool in tools {
                    let name = try #require(tool["name"] as? String)
                    try #require(catalog.updateValue(tool, forKey: name) == nil)
                }
                try #require(catalog["container_list"] != nil && catalog["device_connect"] != nil)
                if let core {
                    try #require(Set(catalog.keys.filter { !$0.contains("__") }) == core)
                }
                let names = Set(catalog.keys.filter { $0.hasPrefix(prefix) })
                if names == expected {
                    if let boundary {
                        if try await watermark() > boundary { return catalog }
                    } else {
                        return catalog
                    }
                }
                guard boundary != nil else {
                    throw MCPFailure("Unexpected initial tool catalog: \(names)")
                }
                try await Task.sleep(for: .milliseconds(250))
            } while ContinuousClock.now < until
            throw MCPFailure("No fresh catalog notification and expected tools for \(prefix)")
        }
    }

    /// Keep the MCP child in the case's isolated CLI home and native counter interval.
    func withMCP(
        _ cli: WendyE2ESession,
        builder: String? = nil,
        traceName: String = "mcp.jsonl",
        _ body: (MCPClient, [String: Any]) async throws -> Void
    ) async throws {
        let directory = try #require(cli.recorder?.testDirectoryPath)
        let url = URL(fileURLWithPath: directory).appendingPathComponent(traceName)
        try Data().write(to: url, options: .withoutOverwriting)
        let streamURL = url.deletingPathExtension().appendingPathExtension("stdout")
        let stderrURL = url.deletingPathExtension().appendingPathExtension("stderr")
        try Data().write(to: streamURL, options: .withoutOverwriting)
        try Data().write(to: stderrURL, options: .withoutOverwriting)
        let rawStderr = try FileHandle(forWritingTo: stderrURL)
        defer { try? rawStderr.close() }
        let rawStdout = try FileHandle(forWritingTo: streamURL)
        defer { try? rawStdout.close() }
        let trace = try FileHandle(forWritingTo: url)
        defer { try? trace.close() }
        var env = try MCPClient.environment(cli)
        if let builder {
            env["WENDY_BUILDX_BUILDER"] = builder
            env["DOCKER_HOST"] = "unix:///var/run/docker.sock"
        }
        let stream = try await cli.startProcess(
            executable: "wendy",
            arguments: ["mcp", "serve", "--tool-groups", "core,setup,observability"],
            environment: env,
            mode: .pipes,
            capture: .streaming,
            timeoutSeconds: 850,
            terminationGraceSeconds: 20
        )
        let client = MCPClient(
            stream: stream,
            trace: trace,
            rawStdout: rawStdout,
            rawStderr: rawStderr
        )
        do {
            let reply = try await client.initialize()
            try await body(client, reply)
            try await client.finish()
            try await stream.cleanup()
        } catch {
            let original = error
            do { try await stream.cleanup() } catch {
                Issue.record("MCP process cleanup failed: \(error)")
            }
            do {
                try await client.closeCapture()
            } catch { Issue.record("Recording final MCP pipe bytes failed: \(error)") }
            throw original
        }
        try await client.closeCapture()
    }
#endif
