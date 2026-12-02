#if os(Linux) || os(macOS)
    import Foundation
    import WendyE2ETesting

    #if os(Linux)
        import Glibc
    #elseif os(macOS)
        import Darwin
    #endif

    /// A durable local service and its real operator commands. The spec orders the commands.
    actor LocalChatAgentService {
        let runtime: LocalChatRuntime
        let directory: URL
        let token: String
        let name: String
        let state = "/home/chat/task-state"
        var serving: (pin: LocalChatRuntime.Pin, label: String, port: Int)?

        init(runtime: LocalChatRuntime, directory: URL, name: String) throws {
            self.runtime = runtime
            self.directory = directory
            self.name = name
            token = (UUID().uuidString + UUID().uuidString).replacingOccurrences(of: "-", with: "")
                .lowercased()
            try LocalChatWire.require(
                name.hasPrefix("operator-") && UUID(uuidString: String(name.dropFirst(9))) != nil,
                "Invalid private operator name"
            )
        }

        func prepare() async throws {
            let config: [String: Any] = [
                "name": name, "profile": "fleet", "workspace": "/project",
                "model": [
                    "provider": "ollama", "model": LocalChatRuntime.model,
                    "base_url": "http://127.0.0.1:11434/v1", "max_tokens": 256,
                ],
                "allow_tools": [], "no_memory": true, "task_timeout_seconds": 180,
            ]
            let bytes = try JSONSerialization.data(
                withJSONObject: config,
                options: [.sortedKeys, .prettyPrinted]
            )
            let root = await runtime.roles.appendingPathComponent("client")
            try LocalChatWire.require(
                !FileManager.default.fileExists(
                    atPath: root.appendingPathComponent("home/chat/task-state").path
                ),
                "Service task state already exists"
            )
            try LocalChatPreparation.write(
                bytes,
                to: root.appendingPathComponent("etc/agent.json"),
                mode: 0o444
            )
            try bytes.write(to: directory.appendingPathComponent("agent-config.json"))
        }

        func start(label: String, port: Int) async throws -> Int {
            try LocalChatWire.require(
                serving == nil && (0...65535).contains(port),
                "Service is already running or port is invalid"
            )
            let args = [
                "serve", "--config", "/etc/agent.json", "--state-dir", state, "--listen",
                "127.0.0.1:\(port)",
            ]
            try await runtime.save(label + ".argv.json", ["wendy", "agent"] + args)
            let process = try await runtime.role(
                "client",
                label: label,
                serviceArguments: args,
                token: token,
                timeout: 350
            )
            let executable = await runtime.roles.appendingPathComponent("client/bin/wendy").path
            let pin = try await runtime.pin(process, executable: executable, uid: 45192)
            // Retain ownership immediately, including a failed readiness observation.
            serving = (pin, label, port)
            let deadline = ContinuousClock.now.advanced(by: .seconds(10))
            let prefix = "Agent \(name) listening at http://127.0.0.1:"
            let suffix = "; state: " + state
            while true {
                let log = Data(try await process.stdoutSnapshot())
                try log.write(to: directory.appendingPathComponent(label + ".log"))
                let rows = String(decoding: log, as: UTF8.self).split(separator: "\n")
                let ready = rows.filter { $0.hasPrefix(prefix) && $0.hasSuffix(suffix) }
                if !ready.isEmpty {
                    try LocalChatWire.require(
                        ready.count == 1,
                        "Ambiguous actual service readiness"
                    )
                    let value = ready[0].dropFirst(prefix.count).dropLast(suffix.count)
                    guard let actual = Int(value), (1...65535).contains(actual),
                        port == 0 || port == actual
                    else {
                        throw LocalChatWire.Failure(
                            description: "Service listened on an unexpected port"
                        )
                    }
                    serving = (pin, label, actual)
                    return actual
                }
                let exited = try await runtime.exited(pin)
                try LocalChatWire.require(!exited, "Service exited before listening")
                try LocalChatWire.require(
                    .now < deadline,
                    "Service readiness deadline; real log retained"
                )
                try await Task.sleep(for: .milliseconds(50))
            }
        }

        @discardableResult
        func command(
            label: String,
            arguments: [String],
            conflict: Bool = false,
            timeout: Double = 15
        ) async throws -> Data {
            guard let serving else {
                throw LocalChatWire.Failure(
                    description: "Start the service before sending operator commands"
                )
            }
            let args = arguments + ["--url", "http://127.0.0.1:\(serving.port)"]
            try await runtime.save(label + ".argv.json", ["wendy", "agent"] + args)
            let process = try await runtime.role(
                "client",
                label: label,
                serviceArguments: args,
                token: token,
                timeout: timeout
            )
            let deadline = ContinuousClock.now.advanced(by: .seconds(timeout))
            var stdout = Data()
            while let bytes = try await process.readStdout(deadline: deadline) {
                stdout.append(contentsOf: bytes)
                try stdout.write(to: directory.appendingPathComponent(label + ".stdout"))
                try LocalChatWire.require(
                    stdout.count <= 4 << 20,
                    "Operator output exceeds four MiB"
                )
            }
            let exit = try await process.wait(deadline: deadline)
            let stderr = Data(try await process.stderrSnapshot())
            try stdout.write(to: directory.appendingPathComponent(label + ".stdout"))
            try stderr.write(to: directory.appendingPathComponent(label + ".stderr"))
            try Data("\(exit.code)\n".utf8).write(
                to: directory.appendingPathComponent(label + ".exit")
            )
            try await process.cleanup()
            if conflict {
                try LocalChatWire.require(
                    exit.code == 1 && exit.signal == 0 && !exit.timedOut && stdout.isEmpty,
                    "Different input with the same request ID did not fail cleanly"
                )
                try LocalChatWire.require(
                    String(decoding: stderr, as: UTF8.self).contains("agent returned HTTP 409"),
                    "Conflict lacked the actual HTTP 409 diagnostic"
                )
            } else {
                try LocalChatWire.require(exit.isSuccess, "Real operator command failed: " + label)
                _ = try JSONSerialization.jsonObject(with: stdout)
            }
            return stdout
        }

        func stop() async throws {
            guard let serving else {
                throw LocalChatWire.Failure(description: "Service is not running")
            }
            try await runtime.stop(serving.pin, with: SIGTERM, label: serving.label, grace: 12)
            try Data(try await serving.pin.launcher.stdoutSnapshot()).write(
                to: directory.appendingPathComponent(serving.label + ".log")
            )
            try Data("0\n".utf8).write(
                to: directory.appendingPathComponent(serving.label + ".exit")
            )
            // Connection refused is a specific observed outcome, not arbitrary curl failure.
            let args =
                try await runtime.namespaceArguments() + [
                    "--", "/usr/bin/curl", "--silent", "--show-error", "--noproxy", "*",
                    "--max-time",
                    "1", "http://127.0.0.1:\(serving.port)/",
                ]
            let refusal = try await runtime.command("/usr/bin/nsenter", args, timeout: 4)
            try LocalChatWire.require(
                refusal.status.exitCode == 7,
                "Stopped service still accepts connections or port observation failed"
            )
            try await runtime.save(
                serving.label + ".stopped.json",
                ["pid": Int(serving.pin.pid), "port": serving.port]
            )
            self.serving = nil
        }
    }

#endif
