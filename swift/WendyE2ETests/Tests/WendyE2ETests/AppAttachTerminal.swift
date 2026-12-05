#if os(macOS) || os(Linux)
    import Foundation
    import WendyE2ETesting
    import Testing

    enum AppAttachTerminal {
        struct TaskIdentity: Equatable {
            let pid: Int
            let startTicks: UInt64
            let processes: String
        }

        static func identity(_ cli: WendyE2ESession, task: String) async throws -> TaskIdentity {
            func ctr(_ args: [String]) async throws -> String {
                let result = try await cli.run(
                    executable: "/usr/bin/env",
                    arguments: [
                        "ctr", "--address", "/run/containerd/containerd.sock", "-n", "default",
                    ] + args,
                    timeoutSeconds: 5
                )
                try result.requireSuccess()
                return result.normalizedStdout
            }
            let lines = try await ctr(["tasks", "list"]).split(separator: "\n")
            try #require(
                lines.first?.split(whereSeparator: \.isWhitespace) == ["TASK", "PID", "STATUS"]
            )
            var tasks: [String: Int] = [:]
            for line in lines.dropFirst() {
                let fields = line.split(whereSeparator: \.isWhitespace)
                try #require(fields.count == 3)
                let pid = try #require(Int(fields[1]))
                try #require(pid > 0 && fields[2] == "RUNNING")
                try #require(tasks.updateValue(pid, forKey: String(fields[0])) == nil)
            }
            let pid = try #require(tasks[task])
            let proc = try String(contentsOfFile: "/proc/\(pid)/stat", encoding: .utf8)
            let end = try #require(proc.lastIndex(of: ")"))
            let fields = proc[proc.index(after: end)...].split(whereSeparator: \.isWhitespace)
            try #require(fields.count > 19)
            let birth = try #require(UInt64(fields[19]))
            let processes = try await ctr(["tasks", "ps", task])
            let rows = processes.split(separator: "\n").map {
                $0.split(whereSeparator: \.isWhitespace)
            }
            try #require(
                rows.count == 2 && rows[0] == ["PID", "INFO"]
                    && rows[1].first == Substring(String(pid))
            )
            return TaskIdentity(pid: pid, startTicks: birth, processes: processes)
        }

        static func readSize(
            _ process: WendyE2ELiveProcess,
            screen: inout WendyE2ETerminalScreen,
            tag: String,
            deadline: ContinuousClock.Instant
        ) async throws -> String {
            // The screen pads the active row with blanks. Wait for the remote newline so
            // "22 3" or even "22 360" cannot be mistaken for the final dimensions.
            var pending: [UInt8] = []
            let prefix = Array((tag + " ").utf8)
            while let chunk = try await process.readStdout(deadline: deadline) {
                for reply in try screen.feed(chunk) {
                    try await process.write(reply, deadline: deadline)
                }
                for byte in chunk {
                    if byte != 10 {
                        pending.append(byte)
                        continue
                    }
                    while pending.last == 13 { pending.removeLast() }
                    if pending.starts(with: prefix) {
                        let row = String(decoding: pending, as: UTF8.self)
                        guard
                            screen.display.contains(where: {
                                $0.replacingOccurrences(
                                    of: #" +$"#,
                                    with: "",
                                    options: .regularExpression
                                ) == row
                            })
                        else { throw AppTerminalError("Remote size row is not visible") }
                        return row
                    }
                    pending.removeAll(keepingCapacity: true)
                }
            }
            throw AppTerminalError("Attach exited before a complete remote size line")

        }

        static func inspect(_ cli: WendyE2ESession, app: HTTPAppFixture) async throws {
            let task = app.app + "_web"
            let initial = try await identity(cli, task: task)
            let nonce = UUID().uuidString.replacingOccurrences(of: "-", with: "").lowercased()
            let hash = try await cli.run(
                executable: "/bin/sh",
                arguments: ["-c", #"printf %s "$1" | sha256sum"#, "hash-input", nonce],
                timeoutSeconds: 5
            )
            try hash.requireSuccess()
            let digest = try #require(hash.stdout.split(separator: " ").first)
            try #require(digest.count == 64 && digest.allSatisfy(\.isHexDigit))
            let home = try #require(cli.env["HOME"])
            let config = URL(fileURLWithPath: home).appendingPathComponent("attach-" + nonce)
            try AuthoringDirectory.createConfig(config)
            // The scenario also owns HOME if setup or the terminal oracle fails.
            defer {
                do { try FileManager.default.removeItem(at: config) } catch { Issue.record(error) }
            }
            let argv = [
                "WENDY_CONFIG_DIR=" + config.path, "WENDY_RUN_NO_CLOUD_FALLBACK=1", "wendy",
                "--device", app.device,
                "device", "attach", app.app, "--", "/bin/sh", "-c",
                #"stty -echo && printf '\nREADY %s\n' "$WENDY_APP_ID" && exec /bin/sh -i"#,
            ]
            try await cli.withProcess(
                executable: "/usr/bin/env",
                arguments: argv,
                mode: .pty(rows: 22, columns: 360),
                timeoutSeconds: 45
            ) { process in
                let original = try #require(await process.initialTerminalAttributes)
                try #require(original.isCanonical)
                var screen = try WendyE2ETerminalScreen(rows: 22, columns: 360)
                func feed(_ chunk: [UInt8], deadline: ContinuousClock.Instant) async throws {
                    for reply in try screen.feed(chunk) {
                        try await process.write(reply, deadline: deadline)
                    }
                }
                func send(_ line: String) async throws {
                    try await process.write(
                        Array((line + "\r").utf8),
                        deadline: .now.advanced(by: .seconds(5))
                    )
                }
                func line(
                    where predicate: (String) -> Bool,
                    deadline: ContinuousClock.Instant
                ) async throws -> String {
                    while true {
                        if let row = screen.display.map({
                            $0.replacingOccurrences(
                                of: #" +$"#,
                                with: "",
                                options: .regularExpression
                            )
                        }).first(where: predicate) {
                            return row
                        }
                        guard let chunk = try await process.readStdout(deadline: deadline) else {
                            throw AppTerminalError("Attach exited before expected terminal line")
                        }
                        try await feed(chunk, deadline: deadline)
                    }
                }
                func size(_ expected: String, previous: String? = nil) async throws {
                    let end = ContinuousClock.now.advanced(by: .seconds(8))
                    while ContinuousClock.now < end {
                        let tag = "winsize-" + UUID().uuidString.prefix(12)
                        try await send("printf '\\n\(tag) '; stty size")
                        let observed = try await readSize(
                            process,
                            screen: &screen,
                            tag: tag,
                            deadline: end
                        )
                        if observed == tag + " " + expected { return }
                        guard let previous, observed == tag + " " + previous else {
                            throw AppTerminalError("Unexpected remote dimensions " + observed)
                        }
                        try await Task.sleep(for: .milliseconds(100))
                    }
                    throw AppTerminalError("Remote terminal resize timed out")
                }
                // Terminal color/cursor probes can temporarily put the local CLI in raw mode
                // before it is forwarding stdin. Synchronize on the app's own output.
                _ = try await line(
                    where: { $0 == "READY " + app.app },
                    deadline: .now.advanced(by: .seconds(8))
                )
                try #require(try await !process.terminalAttributes().isCanonical)
                try await send(#"trap 'printf "\nCLOSED %s\n" "$WENDY_APP_ID"' 0"#)
                try await send(
                    #"test -t 0 && test -t 1 && test -t 2 && printf '\nTTY %s\n' "$WENDY_APP_ID""#
                )
                _ = try await line(
                    where: { $0 == "TTY " + app.app },
                    deadline: .now.advanced(by: .seconds(8))
                )
                try await size("22 360")
                try await send(
                    #"printf '\nINPUT %s\n' "$WENDY_APP_ID"; IFS= read -r value; printf %s "$value" | sha256sum"#
                )
                _ = try await line(
                    where: { $0 == "INPUT " + app.app },
                    deadline: .now.advanced(by: .seconds(8))
                )
                try await send(nonce)
                _ = try await line(
                    where: { $0 == digest + "  -" },
                    deadline: .now.advanced(by: .seconds(8))
                )
                try await process.resize(rows: 37, columns: 117)
                try screen.resize(rows: 37, columns: 117)
                try await size("37 117", previous: "22 360")
                try await finishShell(process, app: app.app, original: original)
            }
            let final = try await identity(cli, task: task)
            try #require(final == initial)
        }

        static func finishShell(
            _ process: WendyE2ELiveProcess,
            app: String,
            original: WendyE2ETerminalAttributes
        ) async throws {
            let closed = "CLOSED " + app
            func witnessedExits() async throws -> Int {
                let text = String(decoding: try await process.stdoutSnapshot(), as: UTF8.self)
                return text.split(whereSeparator: \.isNewline).filter { $0 == closed }.count
            }
            try #require(try await witnessedExits() == 0)
            try #require(try await !process.terminalAttributes().isCanonical)
            try await process.write([4], deadline: .now.advanced(by: .seconds(5)))
            let exit = try await process.wait(deadline: .now.advanced(by: .seconds(5)))
            try exit.requireCleanForegroundExit()
            try #require(try await process.terminalAttributes() == original)
            try #require(try await witnessedExits() == 1)
        }
    }
#endif
