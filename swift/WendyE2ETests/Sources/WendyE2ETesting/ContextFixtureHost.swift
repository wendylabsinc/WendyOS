#if os(macOS) || os(Linux)
    package import Foundation
    import Subprocess
    #if os(macOS)
        import Darwin
    #else
        import Glibc
    #endif

    // Private wire values for the saved-context fixture, never a public command
    // recorder. A single host process owns the listener across every CLI call.
    package struct ContextFixtureRequest: Codable, Sendable {
        package var operation: String
        package var bytes: Data? = nil
        package var arguments: [String]? = nil
        package init(_ operation: String, bytes: Data? = nil, arguments: [String]? = nil) {
            self.operation = operation
            self.bytes = bytes
            self.arguments = arguments
        }
    }

    package struct ContextFixtureReply: Codable, Sendable {
        package var error: String? = nil
        package var endpoint: String? = nil
        package var pid: Int32? = nil
        package var positiveControl: Int? = nil
        package var contacts: Int? = nil
        package var files: [String: Data]? = nil
        package var stdout: String? = nil
        package var stderr: String? = nil
        package var code: Int32? = nil
        package var signal: Int32? = nil
        package var timedOut: Bool? = nil
        package var elapsed: Double? = nil

        package func result(machine: WendyE2EMachine) throws -> WendyE2EShellResult {
            guard let code, let signal, let timedOut, let stdout, let stderr, let elapsed else {
                throw ContextFixtureHostError.invalidProtocol
            }
            if error == "invalidUTF8:stdout" || error == "invalidUTF8:stderr" {
                throw WendyOwnedProcessError.invalidUTF8(
                    stream: error == "invalidUTF8:stdout" ? "stdout" : "stderr",
                    code: code,
                    signal: signal,
                    timedOut: timedOut
                )
            }
            guard error == nil else { throw ContextFixtureHostError.remoteFailure("host response") }
            var result = WendyE2EShellResult(
                machine: machine,
                command: "<private context CLI>",
                processID: pid.map(String.init),
                status: WendyE2EShellStatus(signal == 0 ? .exited(code) : .signaled(signal)),
                duration: .seconds(elapsed),
                stdout: stdout,
                stderr: stderr
            )
            result.timedOut = timedOut
            return result
        }
    }

    package enum ContextFixtureHostError: Error, Equatable {
        case invalidProtocol, deadline, unsafeWorkspace
        case remoteFailure(String)
    }

    /// Entry used only by the prebuilt suite tool on a qualified POSIX CLI host.
    /// EOF closes the persistent observer; a running CLI is bounded independently
    /// by the existing owned runner. The protocol is capped and never logged.
    package func runContextFixtureHost() async throws {
        let env = ProcessInfo.processInfo.environment
        guard let home = env["HOME"], home.hasPrefix("/"), !home.contains("$"),
            URL(fileURLWithPath: FileManager.default.currentDirectoryPath).resolvingSymlinksInPath()
                == URL(fileURLWithPath: home + "/work").resolvingSymlinksInPath()
        else { throw ContextFixtureHostError.unsafeWorkspace }
        let directory = URL(fileURLWithPath: home).appendingPathComponent(".wendy")
        guard !FileManager.default.fileExists(atPath: directory.path) else {
            throw ContextFixtureHostError.unsafeWorkspace
        }
        let observer = try WendyE2ETCPConnectionObserver()
        defer { observer.close() }
        var contacts = 0
        var seeded = false
        let wallDeadline = ContinuousClock.now.advanced(by: .seconds(90))
        let session = try await WendyE2ESession.begin(for: .current)
        let path = directory.appendingPathComponent("config.json")
        func send(_ reply: ContextFixtureReply) throws {
            var bytes = try JSONEncoder().encode(reply)
            guard bytes.count <= 2 * 1024 * 1024 else {
                throw ContextFixtureHostError.invalidProtocol
            }
            bytes.append(10)
            try FileHandle.standardOutput.write(contentsOf: bytes)
        }
        func snapshot() throws -> [String: Data] {
            let parent = try directory.resourceValues(forKeys: [
                .isDirectoryKey, .isSymbolicLinkKey,
            ])
            guard parent.isDirectory == true, parent.isSymbolicLink != true else {
                throw ContextFixtureHostError.unsafeWorkspace
            }
            var files: [String: Data] = [:]
            for name in try FileManager.default.contentsOfDirectory(atPath: directory.path) {
                let url = directory.appendingPathComponent(name)
                let values = try url.resourceValues(forKeys: [
                    .isRegularFileKey, .isSymbolicLinkKey,
                ])
                guard values.isRegularFile == true, values.isSymbolicLink != true else {
                    throw ContextFixtureHostError.unsafeWorkspace
                }
                files[name] = try Data(contentsOf: url)
            }
            return files
        }
        var ready = ContextFixtureReply()
        ready.endpoint = observer.endpoint
        ready.pid = getpid()
        ready.positiveControl = observer.positiveControl
        try send(ready)
        var pending: [UInt8] = []
        while let line = try await contextFixtureLine(&pending, deadline: wallDeadline) {
            let request = try JSONDecoder().decode(ContextFixtureRequest.self, from: Data(line))
            var reply = ContextFixtureReply()
            switch request.operation {
            case "seed", "write":
                guard let bytes = request.bytes, bytes.count <= 512 * 1024,
                    (try JSONSerialization.jsonObject(with: bytes)) is [String: Any]
                else { throw ContextFixtureHostError.invalidProtocol }
                if request.operation == "seed" {
                    guard !seeded else { throw ContextFixtureHostError.invalidProtocol }
                    try FileManager.default.createDirectory(
                        at: directory,
                        withIntermediateDirectories: false,
                        attributes: [.posixPermissions: 0o700]
                    )
                    try Data("unrelated configuration SENTINEL".utf8).write(
                        to: directory.appendingPathComponent("preserve.txt")
                    )
                    seeded = true
                }
                guard seeded else { throw ContextFixtureHostError.invalidProtocol }
                _ = try snapshot()
                try bytes.write(to: path)
            case "snapshot":
                guard seeded else { throw ContextFixtureHostError.invalidProtocol }
                reply.files = try snapshot()
            case "run":
                guard seeded, let arguments = request.arguments else {
                    throw ContextFixtureHostError.invalidProtocol
                }
                let selected = ["HOME", "PATH", "GOCOVERDIR", "TMPDIR", "TEMP", "TMP"]
                    .filter { env[$0] != nil }
                let entries =
                    selected + [
                        "WENDY_CONFIG_DIR=\(directory.path)", "WENDY_ANALYTICS=false",
                        "WENDY_NO_UPDATE_CHECK=1", "WENDY_SECRET_STORE=file", "CI=1", "NO_COLOR=1",
                    ]
                do {
                    let result = try await session.run(
                        executable: WendyE2ESession.processRunnerPath(),
                        arguments: ["--exec-environment", String(entries.count)] + entries
                            + ["wendy"] + arguments,
                        timeoutSeconds: 8,
                        requireUTF8: true,
                        recording: .privateCommand
                    )
                    reply.pid = result.processID.flatMap(Int32.init)
                    reply.code = Int32(result.status.exitCode ?? -1)
                    reply.signal = result.status.terminationSignal ?? 0
                    reply.timedOut = result.timedOut
                    reply.stdout = result.stdout
                    reply.stderr = result.stderr
                    let duration = result.duration.components
                    reply.elapsed = Double(duration.seconds) + Double(duration.attoseconds) / 1e18
                } catch WendyOwnedProcessError.invalidUTF8(
                    let stream,
                    let code,
                    let signal,
                    let timedOut
                ) {
                    reply.error = "invalidUTF8:" + stream
                    reply.code = code
                    reply.signal = signal
                    reply.timedOut = timedOut
                    reply.stdout = ""
                    reply.stderr = ""
                    reply.elapsed = 0
                }
            case "observe", "finish": break
            default: throw ContextFixtureHostError.invalidProtocol
            }
            contacts += try observer.drain()
            reply.contacts = contacts
            reply.positiveControl = observer.positiveControl
            if request.operation == "finish" { observer.close() }
            try send(reply)
            if request.operation == "finish" { return }
        }
    }

    // Nonblocking bounded reads let EOF and the host's own wall-clock bound be
    // observed even when the coordinator disappears without a final request.
    private func contextFixtureLine(
        _ pending: inout [UInt8],
        deadline: ContinuousClock.Instant
    ) async throws -> [UInt8]? {
        while true {
            guard pending.count <= 2 * 1024 * 1024 else {
                throw ContextFixtureHostError.invalidProtocol
            }
            if let end = pending.firstIndex(of: 10) {
                let line = Array(pending[..<end])
                pending.removeFirst(end + 1)
                return line
            }
            guard .now < deadline else { throw ContextFixtureHostError.deadline }
            var descriptor = pollfd(fd: STDIN_FILENO, events: Int16(POLLIN), revents: 0)
            let available = poll(&descriptor, 1, 0)
            if available < 0 && errno != EINTR { throw ContextFixtureHostError.invalidProtocol }
            if available > 0 {
                var bytes = [UInt8](repeating: 0, count: 16 * 1024)
                let count = read(STDIN_FILENO, &bytes, bytes.count)
                if count == 0 {
                    guard pending.isEmpty else { throw ContextFixtureHostError.invalidProtocol }
                    return nil
                }
                guard count > 0 else {
                    if errno == EINTR { continue }
                    throw ContextFixtureHostError.invalidProtocol
                }
                pending.append(contentsOf: bytes.prefix(count))
            } else {
                try await Task.sleep(for: .milliseconds(5))
            }
        }
    }
#endif
