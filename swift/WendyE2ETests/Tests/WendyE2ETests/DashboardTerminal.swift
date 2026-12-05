#if os(Linux) || os(macOS)
    import Foundation
    import Testing
    import WendyE2ETesting
    #if os(Linux)
        import Glibc
    #else
        import Darwin
    #endif

    /// One dashboard or app-list interaction. Process supervision and screen decoding belong to the harness.
    actor DashboardTerminal {
        let child: WendyE2ELiveProcess
        private var screen: WendyE2ETerminalScreen
        private let forbidden: [Data]
        private let check: @Sendable ([String]) throws -> Void
        private var suffix = Data()
        private var offset = 0

        init(
            _ child: WendyE2ELiveProcess,
            rows: Int = 22,
            columns: Int = 360,
            forbidden: [String],
            check: @escaping @Sendable ([String]) throws -> Void
        ) throws {
            self.child = child
            self.forbidden = forbidden.map { Data($0.utf8) }
            self.check = check
            screen = try WendyE2ETerminalScreen(rows: rows, columns: columns)
        }

        private func consume(_ bytes: [UInt8], reply: Bool = true) async throws {
            guard !bytes.isEmpty else { return }
            offset += bytes.count
            suffix.append(contentsOf: bytes)
            guard !forbidden.contains(where: { suffix.range(of: $0) != nil }) else {
                throw DashboardFailure("Peer log token in dashboard transcript")
            }
            suffix = suffix.suffix(max(0, (forbidden.map(\.count).max() ?? 1) - 1))
            // A single read can contain an error frame and the erase or alternate-screen
            // exit that follows it. Inspect the displayed text before each control.
            var start = bytes.startIndex
            for end in bytes.indices where bytes[end] < 0x20 && end > start {
                try await render(bytes[start..<end], reply: reply)
                start = end
            }
            try await render(bytes[start...], reply: reply)
        }

        private func render(_ bytes: ArraySlice<UInt8>, reply: Bool) async throws {
            let responses = try screen.feed(Array(bytes))
            try check(screen.display)
            if reply {
                for response in responses {
                    try await child.write(response, deadline: .now.advanced(by: .seconds(2)))
                }
            }
        }

        func until<T: Sendable>(
            _ label: String,
            seconds: Int = 8,
            _ match: @Sendable ([String]) -> T?
        ) async throws -> T {
            try await untilScreen(label, seconds: seconds) { match($0.display) }
        }

        func untilScreen<T: Sendable>(
            _ label: String,
            seconds: Int = 8,
            _ match: @Sendable (WendyE2ETerminalScreen) throws -> T?
        ) async throws -> T {
            let deadline = ContinuousClock.now.advanced(by: .seconds(seconds))
            while ContinuousClock.now < deadline {
                if let value = try match(screen) { return value }
                do {
                    guard let bytes = try await child.readStdout(deadline: deadline) else {
                        throw DashboardFailure("Dashboard exited waiting for \(label)")
                    }
                    try await consume(bytes)
                } catch WendyE2ELiveProcessError.deadlineExceeded {
                    break
                }
            }
            throw DashboardFailure("Timed out waiting for \(label)")
        }

        func waitFor(
            _ label: String,
            seconds: Int = 8,
            _ match: @Sendable ([String]) -> Bool
        ) async throws {
            _ = try await until(label, seconds: seconds) { match($0) ? true : nil }
        }

        func send(_ key: String) async throws {
            try await child.write(Array(key.utf8), deadline: .now.advanced(by: .seconds(2)))
        }

        func resize(rows: Int, columns: Int) async throws {
            try screen.resize(rows: rows, columns: columns)
            try await child.resize(rows: UInt16(rows), columns: UInt16(columns))
        }

        func save(_ file: URL) async throws {
            let bytes = try await child.stdoutSnapshot()
            try Data(bytes).write(to: file, options: .withoutOverwriting)
            try await consume(Array(bytes.dropFirst(offset)), reply: false)
        }

        func quit() async throws {
            let original = try #require(await child.initialTerminalAttributes)
            let active = try await child.terminalAttributes()
            guard !active.isCanonical else { throw DashboardFailure("CLI never entered raw mode") }
            try await send("q")
            let deadline = ContinuousClock.now.advanced(by: .seconds(5))
            while let bytes = try await child.readStdout(deadline: deadline) {
                try await consume(bytes, reply: false)
            }
            let exit = try await child.wait(deadline: deadline)
            guard exit.isSuccess else { throw DashboardFailure("q exited with \(exit)") }
            try exit.requireCleanForegroundExit()
            let restored = try await child.terminalAttributes()
            guard restored == original else {
                throw DashboardFailure("q did not restore terminal attributes")
            }
            guard kill(-exit.pid, 0) == -1 && errno == ESRCH else {
                throw DashboardFailure("PTY group survived q")
            }
        }
    }

    extension DashboardRuntime {
        func terminal(
            _ command: [String],
            config: URL,
            transcript: String,
            colored: Bool = false,
            forbidden: [String] = [],
            check: @escaping @Sendable ([String]) throws -> Void,
            body: @escaping @Sendable (DashboardTerminal) async throws -> Void
        ) async throws {
            let directory = try #require(cli.recorder?.testDirectoryPath)
            let file = URL(fileURLWithPath: directory).appendingPathComponent(transcript)
            var argv = ["-u", "CI"]
            if colored { argv += ["-u", "NO_COLOR"] }
            argv += colored ? ["TERM=xterm-256color", "COLORTERM=truecolor"] : ["NO_COLOR=1"]
            argv += [
                "WENDY_CONFIG_DIR=\(config.path)", "WENDY_RUN_NO_CLOUD_FALLBACK=1",
                "COLORFGBG=15;0", "WENDY_ANALYTICS=false", "WENDY_NO_UPDATE_CHECK=1",
                "wendy", "--device", "127.0.0.1:50051",
            ] + command
            try await cli.withProcess(
                executable: "/usr/bin/env",
                arguments: argv,
                mode: .pty(rows: 22, columns: 360),
                timeoutSeconds: 75
            ) { child in
                let terminal = try DashboardTerminal(child, forbidden: forbidden, check: check)
                do {
                    try await body(terminal)
                    try await terminal.quit()
                } catch {
                    do { try await child.cleanup() } catch {
                        Issue.record(error, "Dashboard cleanup failed")
                    }
                    do { try await terminal.save(file) } catch {
                        Issue.record(error, "Dashboard transcript cleanup failed")
                    }
                    throw error
                }
                try await terminal.save(file)
            }
        }
    }
#endif
