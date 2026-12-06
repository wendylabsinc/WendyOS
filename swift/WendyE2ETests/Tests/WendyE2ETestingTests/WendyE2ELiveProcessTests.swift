#if os(macOS) || os(Linux)
    import Foundation
    import Testing
    @testable import WendyE2ETesting
    #if os(macOS)
        import Darwin
    #else
        import Glibc
    #endif

    @Suite(.serialized)
    struct WendyE2ELiveProcessTests {
        private func session(
            directory: String? = nil,
            env: [String: String] = [:]
        ) async throws -> WendyE2ESession {
            try await WendyE2ESession.begin(for: .current, workingDirectory: directory, env: env)
        }

        private func until(
            _ child: WendyE2ELiveProcess,
            contains marker: String
        ) async throws -> [UInt8] {
            let deadline = ContinuousClock.now.advanced(by: .seconds(3))
            var bytes: [UInt8] = []
            while !String(decoding: bytes, as: UTF8.self).contains(marker) {
                guard let next = try await child.readStdout(deadline: deadline) else {
                    Issue.record("EOF before expected control marker")
                    return bytes
                }
                bytes += next
            }
            return bytes
        }

        private func all(_ child: WendyE2ELiveProcess) async throws -> [UInt8] {
            let deadline = ContinuousClock.now.advanced(by: .seconds(4))
            var bytes: [UInt8] = []
            while let next = try await child.readStdout(deadline: deadline) { bytes += next }
            return bytes
        }

        private func exactly(_ child: WendyE2ELiveProcess, count: Int) async throws -> [UInt8] {
            let deadline = ContinuousClock.now.advanced(by: .seconds(3))
            var bytes: [UInt8] = []
            while bytes.count < count {
                let next = try #require(await child.readStdout(deadline: deadline))
                bytes.append(contentsOf: next)
            }
            #expect(bytes.count == count)
            return bytes
        }

        private func absent(_ pid: Int32) {
            #expect(pid > 0)
            #expect(kill(pid, 0) == -1)
            #expect(errno == ESRCH)
        }

        @Test
        func `pipe preserves raw bytes closes stdin observes EOF and exact exit`() async throws {
            let session = try await session()
            let child = try await session.startProcess(executable: "/bin/cat", timeoutSeconds: 5)
            let payload: [UInt8] = [255, 0, 97, 10]
            try await child.write(payload, deadline: .now.advanced(by: .seconds(1)))
            try await child.closeStdin()
            #expect(try await all(child) == payload)
            let exit = try await child.wait(deadline: .now.advanced(by: .seconds(2)))
            #expect(exit.isSuccess)
            #expect(try await child.stderrSnapshot().isEmpty)
            absent(exit.pid)
        }

        @Test
        func `merged pipes preserve one ordered byte stream without a terminal`() async throws {
            let session = try await session()
            let child = try await session.startProcess(
                executable: "/bin/sh",
                arguments: ["-c", "printf out; printf err >&2"],
                mode: .mergedPipes,
                timeoutSeconds: 5
            )

            let output = try await all(child)
            let exit = try await child.wait(deadline: .now.advanced(by: .seconds(2)))
            #expect(String(decoding: output, as: UTF8.self) == "outerr")
            #expect(exit.isSuccess)
            #expect(try await child.stderrSnapshot().isEmpty)
            absent(exit.pid)
        }

        @Test
        func `ready barrier includes pending partial bytes and stderr drains independently`()
            async throws
        {
            let session = try await session()
            try await session.withProcess(
                executable: "/bin/sh",
                arguments: [
                    "-c",
                    "printf partial; IFS= read -r line; printf ':%s\\n' \"$line\"; printf error >&2; exit 7",
                ],
                timeoutSeconds: 5
            ) { child in
                // Give the child time to queue bytes, then request the kernel barrier.
                try await Task.sleep(for: .milliseconds(50))
                let pending = try await child.consumeReadyStdout()
                #expect(String(decoding: pending, as: UTF8.self) == "partial")
                #expect(try await child.consumeReadyStdout().isEmpty)
                try await child.write(
                    Array("next\n".utf8),
                    deadline: .now.advanced(by: .seconds(1))
                )
                #expect(String(decoding: try await all(child), as: UTF8.self) == ":next\n")
                let exit = try await child.wait(deadline: .now.advanced(by: .seconds(2)))
                #expect(exit.code == 7)
                #expect(exit.signal == 0)
                #expect(!exit.timedOut)
                #expect(
                    String(decoding: try await child.stderrSnapshot(), as: UTF8.self) == "error"
                )
                absent(exit.pid)
            }
        }

        @Test
        func `read deadline is distinct from EOF and retains later output`() async throws {
            let session = try await session()
            try await session.withProcess(
                executable: "/bin/sh",
                arguments: ["-c", "sleep 0.15; printf later"],
                timeoutSeconds: 5
            ) { child in
                do {
                    _ = try await child.readStdout(deadline: .now.advanced(by: .milliseconds(10)))
                    Issue.record("Read deadline incorrectly reported output or EOF")
                } catch let error as WendyE2ELiveProcessError {
                    #expect(error == .deadlineExceeded(operation: "read"))
                }
                #expect(String(decoding: try await all(child), as: UTF8.self) == "later")
                #expect(try await child.wait(deadline: .now.advanced(by: .seconds(2))).isSuccess)
            }
        }

        @Test
        func `blocked writes honor deadline and broken pipe does not signal the test runner`()
            async throws
        {
            let session = try await session()
            try await session.withProcess(
                executable: "/bin/sh",
                arguments: ["-c", "printf ready; sleep 10"],
                timeoutSeconds: 5,
                terminationGraceSeconds: 0.05
            ) { child in
                _ = try await until(child, contains: "ready")
                do {
                    try await child.write(
                        [UInt8](repeating: 120, count: 1024 * 1024),
                        deadline: .now.advanced(by: .milliseconds(30))
                    )
                    Issue.record("A full unread pipe accepted an unbounded write")
                } catch let error as WendyE2ELiveProcessError {
                    #expect(error == .deadlineExceeded(operation: "write"))
                }
            }
            try await session.withProcess(
                executable: "/bin/sh",
                arguments: ["-c", "exec 0<&-; printf closed; sleep 10"],
                timeoutSeconds: 5,
                terminationGraceSeconds: 0.05
            ) { child in
                _ = try await until(child, contains: "closed")
                do {
                    try await child.write([1], deadline: .now.advanced(by: .seconds(1)))
                    Issue.record("A closed child stdin accepted data")
                } catch let error as WendyE2ELiveProcessError {
                    #expect(error == .systemCall(operation: "write", code: EPIPE))
                }
            }
        }

        @Test
        func `cancellation terminates and reaps before returning`() async throws {
            let session = try await session()
            let child = try await session.startProcess(
                executable: "/bin/sh",
                arguments: ["-c", "printf ready; sleep 30"],
                timeoutSeconds: 10,
                terminationGraceSeconds: 0.05
            )
            _ = try await until(child, contains: "ready")
            let pid = await child.pid
            let task = Task { try await child.readStdout(deadline: .now.advanced(by: .seconds(8))) }
            try await Task.sleep(for: .milliseconds(20))
            task.cancel()
            do {
                _ = try await task.value
                Issue.record("Canceled read succeeded")
            } catch is CancellationError {}
            absent(pid)
            try await child.cleanup()
        }

        @Test
        func `TERM grace permits child cleanup and normal exit before escalation`() async throws {
            let session = try await session()
            let child = try await session.startProcess(
                executable: "/bin/sh",
                arguments: [
                    "-c", "trap 'printf cleanup; exit 0' TERM; printf ready; while :; do :; done",
                ],
                timeoutSeconds: 5,
                terminationGraceSeconds: 1
            )
            _ = try await until(child, contains: "ready")
            try await child.cleanup()
            let exit = try await child.wait(deadline: .now.advanced(by: .seconds(1)))
            #expect(exit.isSuccess)
            #expect(
                String(decoding: try await child.stdoutSnapshot(), as: UTF8.self) == "readycleanup"
            )
            absent(exit.pid)
        }

        @Test
        func `wall timeout forces an ignoring child and retains timeout identity`() async throws {
            let session = try await session()
            let start = ContinuousClock.now
            let child = try await session.startProcess(
                executable: "/bin/sh",
                arguments: ["-c", "trap '' TERM; printf ready; while :; do :; done"],
                timeoutSeconds: 0.15,
                terminationGraceSeconds: 0.05
            )
            let exit = try await child.wait(deadline: .now.advanced(by: .seconds(3)))
            #expect(exit.timedOut)
            #expect(exit.signal == SIGKILL)
            #expect(exit.code == -1)
            #expect(start.duration(to: .now) < .seconds(3))
            absent(exit.pid)
        }

        @Test
        func `PTY resize changes the controlling terminal and delivers WINCH`() async throws {
            let session = try await session()
            let script =
                "trap 'printf resized:; stty size < /dev/tty; exit 0' WINCH; stty size < /dev/tty; printf ready; while :; do sleep .02; done"
            let child = try await session.startProcess(
                executable: "/bin/sh",
                arguments: ["-c", script],
                mode: .pty(rows: 45, columns: 140),
                timeoutSeconds: 4
            )
            do {
                let before = String(
                    decoding: try await until(child, contains: "ready"),
                    as: UTF8.self
                )
                #expect(before.contains("45 140"))
                try await child.resize(rows: 30, columns: 100)
                let after = String(decoding: try await all(child), as: UTF8.self)
                #expect(after.contains("resized:30 100"))
                #expect(try await child.wait(deadline: .now.advanced(by: .seconds(2))).isSuccess)
                await #expect(throws: WendyE2ELiveProcessError.alreadyExited) {
                    try await child.resize(rows: 20, columns: 80)
                }
                absent(await child.pid)
                try await child.cleanup()
            } catch {
                try await child.cleanup()
                throw error
            }
        }

        @Test
        func `resize rejects pipes and zero dimensions without terminating the child`() async throws
        {
            let session = try await session()
            try await session.withProcess(
                executable: "/bin/cat",
                mode: .pipes,
                timeoutSeconds: 3
            ) { child in
                await #expect(throws: WendyE2ELiveProcessError.notPTY) {
                    try await child.resize(rows: 20, columns: 80)
                }
                try await child.closeStdin()
                #expect(try await child.wait(deadline: .now.advanced(by: .seconds(2))).isSuccess)
            }
            try await session.withProcess(
                executable: "/bin/sh",
                arguments: ["-c", "printf ready; IFS= read -r line; stty size < /dev/tty"],
                mode: .pty(rows: 45, columns: 140),
                timeoutSeconds: 3
            ) { child in
                _ = try await until(child, contains: "ready")
                for (rows, columns): (UInt16, UInt16) in [(0, 80), (20, 0)] {
                    await #expect(throws: WendyE2ELiveProcessError.invalidConfiguration) {
                        try await child.resize(rows: rows, columns: columns)
                    }
                }
                try await child.write([13], deadline: .now.advanced(by: .seconds(1)))
                #expect(String(decoding: try await all(child), as: UTF8.self).contains("45 140"))
                #expect(try await child.wait(deadline: .now.advanced(by: .seconds(2))).isSuccess)
            }
        }

        @Test
        func `PTY has a real controlling terminal geometry split prompts and restored termios`()
            async throws
        {
            let session = try await session()
            let script =
                "stty size < /dev/tty; printf '%s\\n' \"$TERM\"; printf pro; sleep 0.05; printf mpt:; IFS= read -r line; stty -echo; printf 'accepted:%s\\n' \"$line\"; stty echo; exit 0"
            let child = try await session.startProcess(
                executable: "/bin/sh",
                arguments: ["-c", script],
                environment: ["PATH": "/usr/bin:/bin"],
                mode: .pty(rows: 45, columns: 140),
                timeoutSeconds: 5
            )
            let before = try #require(await child.initialTerminalAttributes)
            let prompt = String(
                decoding: try await until(child, contains: "prompt:"),
                as: UTF8.self
            )
            #expect(prompt.contains("45 140"))
            #expect(prompt.contains("xterm-256color"))
            try await child.write(Array("answer\n".utf8), deadline: .now.advanced(by: .seconds(1)))
            #expect(
                String(decoding: try await all(child), as: UTF8.self).contains("accepted:answer")
            )
            #expect(try await child.wait(deadline: .now.advanced(by: .seconds(2))).isSuccess)
            #expect(try await child.terminalAttributes() == before)
            absent(await child.pid)
        }

        @Test
        func `PTY EOF and child signal use owned terminal and exact exit`() async throws {
            let session = try await session()
            let child = try await session.startProcess(
                executable: "/bin/sh",
                arguments: ["-c", "printf ready; IFS= read -r value; test -z \"$value\"; exit 4"],
                mode: .pty(rows: 48, columns: 128),
                timeoutSeconds: 5
            )
            _ = try await until(child, contains: "ready")
            try await child.sendEOF(deadline: .now.advanced(by: .seconds(1)))
            let exit = try await child.wait(deadline: .now.advanced(by: .seconds(2)))
            #expect(exit.code == 4)
            absent(exit.pid)
            let interrupted = try await session.startProcess(
                executable: "/bin/sh",
                arguments: ["-c", "trap 'exit 9' INT; printf first; while :; do :; done"],
                timeoutSeconds: 5
            )
            _ = try await until(interrupted, contains: "first")
            try await interrupted.signal(SIGINT, deadline: .now.advanced(by: .seconds(1)))
            let interruptedExit = try await interrupted.wait(
                deadline: .now.advanced(by: .seconds(2))
            )
            #expect(interruptedExit.code == 9)
            absent(interruptedExit.pid)
        }

        @Test
        func `session cwd and exact environment do not inherit scoped values`() async throws {
            let directory = FileManager.default.temporaryDirectory.appendingPathComponent(
                "wendy-live-cwd-\(UUID().uuidString)"
            )
            try FileManager.default.createDirectory(
                at: directory,
                withIntermediateDirectories: false
            )
            defer { try? FileManager.default.removeItem(at: directory) }
            let session = try await session(
                directory: directory.path,
                env: ["WENDY_SCOPED": "session"]
            )
            try await session.withProcess(
                executable: "/bin/sh",
                arguments: [
                    "-c",
                    "printf '%s|%s|%s|%s' \"$WENDY_SCOPED\" \"$GOCOVERDIR\" \"$PATH\" \"$PWD\"",
                ],
                environment: ["PATH": "/usr/bin:/bin", "GOCOVERDIR": "owned-coverage"],
                timeoutSeconds: 5,
                recording: .privateCommand
            ) { child in
                let text = String(decoding: try await all(child), as: UTF8.self)
                #expect(
                    text
                        == "|owned-coverage|/usr/bin:/bin|\(directory.path.replacingOccurrences(of: "/var/", with: "/private/var/"))"
                        || text == "|owned-coverage|/usr/bin:/bin|\(directory.path)"
                )
                #expect(try await child.wait(deadline: .now.advanced(by: .seconds(2))).isSuccess)
            }
        }

        @Test
        func `transcript overflow fails visibly and still reaps`() async throws {
            let session = try await session()
            let child = try await session.startProcess(
                executable: "/bin/sh",
                arguments: [
                    "-c",
                    "printf ready; IFS= read -r line; while :; do printf 123456789012345678901234567890; done",
                ],
                timeoutSeconds: 5,
                terminationGraceSeconds: 0.05,
                transcriptLimit: 1024
            )
            _ = try await until(child, contains: "ready")
            try await child.write([10], deadline: .now.advanced(by: .seconds(1)))
            do {
                _ = try await child.wait(deadline: .now.advanced(by: .seconds(3)))
                Issue.record("Overflow was hidden")
            } catch let error as WendyE2ELiveProcessError {
                #expect(error == .outputLimitExceeded(limit: 1024))
            }
            do { try await child.cleanup() } catch let error as WendyE2ELiveProcessError {
                #expect(error == .outputLimitExceeded(limit: 1024))
            }
            absent(await child.pid)
        }

        @Test
        func `setup failure is distinct and does not leave a child`() async throws {
            let session = try await session()
            do {
                _ = try await session.startProcess(
                    executable: "/bin/sh",
                    mode: .pty(rows: 0, columns: 140),
                    timeoutSeconds: 5
                )
                Issue.record("Invalid PTY geometry succeeded")
            } catch let error as WendyE2ELiveProcessError {
                #expect(error == .invalidConfiguration)
            }
        }

        @Test
        func `missing executable is reported and leaves the session usable`() async throws {
            let session = try await session()
            let missing = FileManager.default.temporaryDirectory
                .appendingPathComponent("wendy-e2e-missing-\(UUID().uuidString)")
            let child = try await session.startProcess(
                executable: missing.path,
                timeoutSeconds: 5,
                recording: .privateCommand
            )
            let pid = await child.pid
            let exit = try await child.wait(deadline: .now.advanced(by: .seconds(2)))
            #expect(exit.code == 126)
            #expect(!exit.timedOut)
            absent(pid)

            let followUp = try await session.run(executable: "/usr/bin/true", timeoutSeconds: 5)
            #expect(followUp.status.isSuccess)
        }

        @Test
        func `failed supervisor launch removes private state and leaves the session usable`()
            async throws
        {
            let files = FileManager.default
            let root = files.temporaryDirectory.appendingPathComponent(UUID().uuidString)
            try files.createDirectory(at: root, withIntermediateDirectories: false)
            defer { try? files.removeItem(at: root) }
            let session = try await session()
            let missingRunner = root.appendingPathComponent("missing-process-runner")

            var launchFailed = false
            do {
                _ = try WendyE2ELiveProcess(
                    session: session,
                    argv: ["/usr/bin/true"],
                    command: "<private command>",
                    prefix: [],
                    environment: ["PATH": "/usr/bin:/bin"],
                    mode: .pipes,
                    capture: .boundedTranscript,
                    timeoutSeconds: 5,
                    terminationGraceSeconds: 2,
                    transcriptLimit: 1024,
                    recording: .privateCommand,
                    runnerURL: missingRunner,
                    temporaryDirectory: root
                )
            } catch {
                launchFailed = true
            }

            #expect(launchFailed)
            #expect(try files.contentsOfDirectory(atPath: root.path).isEmpty)
            let followUp = try await session.run(executable: "/usr/bin/true", timeoutSeconds: 5)
            #expect(followUp.status.isSuccess)
            try await session.end()
        }

        @Test
        func `PTY final observation detects an unrestored terminal`() async throws {
            let session = try await session()
            let child = try await session.startProcess(
                executable: "/bin/sh",
                arguments: ["-c", "stty -echo; printf changed"],
                mode: .pty(rows: 48, columns: 128),
                timeoutSeconds: 5
            )
            let before = try #require(await child.initialTerminalAttributes)
            #expect(try await child.wait(deadline: .now.advanced(by: .seconds(2))).isSuccess)
            let after = try await child.terminalAttributes()
            #expect(before.echoesInput)
            #expect(!after.echoesInput)
            #expect(after != before)
            absent(await child.pid)
        }

        @Test
        func `stderr larger than pipe capacity drains before stdout is consumed`() async throws {
            let session = try await session()
            try await session.withProcess(
                executable: "/bin/sh",
                arguments: [
                    "-c", "dd if=/dev/zero bs=1024 count=128 1>&2 2>/dev/null; printf finished",
                ],
                timeoutSeconds: 5
            ) { child in
                let output = try await all(child)
                #expect(String(decoding: output, as: UTF8.self) == "finished")
                #expect(try await child.wait(deadline: .now.advanced(by: .seconds(2))).isSuccess)
                let stderr = try await child.stderrSnapshot()
                #expect(stderr.count == 128 * 1024)
                #expect(stderr.allSatisfy { $0 == 0 })
            }
        }

        @Test
        func `throwing a body assertion reaps the owned child`() async throws {
            enum BodyFailure: Error { case expected }
            actor Identity {
                var pid: Int32 = -1
                func set(_ value: Int32) { pid = value }
            }
            let identity = Identity()
            let session = try await session()
            do {
                try await session.withProcess(
                    executable: "/bin/sh",
                    arguments: ["-c", "printf ready; sleep 20"],
                    timeoutSeconds: 5,
                    terminationGraceSeconds: 0.05
                ) { child in
                    _ = try await until(child, contains: "ready")
                    await identity.set(child.pid)
                    throw BodyFailure.expected
                }
            } catch BodyFailure.expected {}
            absent(await identity.pid)
        }

        @Test
        func `closing stdin during a blocked write reports stdin closed without aborting`()
            async throws
        {
            let session = try await session()
            let child = try await session.startProcess(
                executable: "/bin/sh",
                arguments: ["-c", "printf ready; sleep 20"],
                timeoutSeconds: 5,
                terminationGraceSeconds: 0.05
            )
            _ = try await until(child, contains: "ready")
            let writing = Task {
                try await child.write(
                    [UInt8](repeating: 65, count: 1024 * 1024),
                    deadline: .now.advanced(by: .seconds(2))
                )
            }
            // Far more than pipe capacity is queued without a child reader.
            try await Task.sleep(for: .milliseconds(50))
            try await child.closeStdin()
            do {
                try await writing.value
                Issue.record("Closed stdin accepted an entire blocked write")
            } catch let error as WendyE2ELiveProcessError { #expect(error == .stdinClosed) }
            try await child.cleanup()
            absent(await child.pid)
        }

        @Test
        func `cleanup during a blocked write never uses a closed handle`() async throws {
            let session = try await session()
            let child = try await session.startProcess(
                executable: "/bin/sh",
                arguments: ["-c", "printf ready; sleep 20"],
                timeoutSeconds: 5,
                terminationGraceSeconds: 0.05
            )
            _ = try await until(child, contains: "ready")
            let writing = Task {
                try await child.write(
                    [UInt8](repeating: 65, count: 1024 * 1024),
                    deadline: .now.advanced(by: .seconds(2))
                )
            }
            try await Task.sleep(for: .milliseconds(50))
            try await child.cleanup()
            do {
                try await writing.value
                Issue.record("Reaped child accepted an entire blocked write")
            } catch let error as WendyE2ELiveProcessError {
                #expect(
                    error == .stdinClosed || error == .alreadyExited
                        || error == .systemCall(operation: "write", code: EPIPE)
                )
            }
            absent(await child.pid)
        }

        @Test
        func `child stdout EOF is visible while stdin request and process remain live`()
            async throws
        {
            let session = try await session()
            try await session.withProcess(
                executable: "/bin/sh",
                arguments: [
                    "-c", "printf ready; exec 1>&-; IFS= read -r done; test \"$done\" = finish",
                ],
                timeoutSeconds: 5,
                terminationGraceSeconds: 0.05
            ) { child in
                #expect(
                    String(decoding: try await until(child, contains: "ready"), as: UTF8.self)
                        == "ready"
                )
                #expect(
                    try await child.readStdout(deadline: .now.advanced(by: .milliseconds(300)))
                        == nil
                )
                let pid = await child.pid
                #expect(kill(pid, 0) == 0)
                try await child.write(
                    Array("finish\n".utf8),
                    deadline: .now.advanced(by: .seconds(1))
                )
                #expect(try await child.wait(deadline: .now.advanced(by: .seconds(2))).isSuccess)
                #expect(try await child.readStdout(deadline: .now) == nil)
                absent(pid)
            }
        }

        @Test
        func `live supervisor reports a post spawn failure after closing its stdio`() async throws {
            let directory = FileManager.default.temporaryDirectory.appendingPathComponent(
                "wendy-live-error-\(UUID().uuidString)"
            )
            try FileManager.default.createDirectory(
                at: directory,
                withIntermediateDirectories: false,
                attributes: [.posixPermissions: 0o700]
            )
            defer { try? FileManager.default.removeItem(at: directory) }
            let request = WendyLiveRequest(
                arguments: ["/bin/sh", "-c", "sleep 20"],
                timeoutSeconds: 0.2,
                terminationGraceSeconds: 0.05,
                controllingTTY: false
            )
            try JSONEncoder().encode(request).write(
                to: directory.appendingPathComponent("request.json")
            )
            let supervisor = Process()
            supervisor.executableURL = URL(fileURLWithPath: try WendyE2ESession.processRunnerPath())
            supervisor.arguments = ["--live", directory.path]
            supervisor.standardInput = FileHandle.nullDevice
            supervisor.standardOutput = FileHandle.nullDevice
            supervisor.standardError = FileHandle.nullDevice
            try supervisor.run()
            let deadline = ContinuousClock.now.advanced(by: .seconds(3))
            let startedURL = directory.appendingPathComponent("started")
            while !FileManager.default.fileExists(atPath: startedURL.path) {
                try #require(supervisor.isRunning && .now < deadline)
                try await Task.sleep(for: .milliseconds(5))
            }
            let child = try JSONDecoder().decode(Int32.self, from: Data(contentsOf: startedURL))
            // Our exact directory disappears after successful spawn. Publishing
            // teardown metadata must fail without writing to closed stderr.
            try FileManager.default.removeItem(at: directory)
            while supervisor.isRunning {
                try #require(.now < deadline)
                try await Task.sleep(for: .milliseconds(5))
            }
            #expect(supervisor.terminationReason == .exit)
            #expect(supervisor.terminationStatus == 125)
            absent(child)
        }

        @Test
        func `private recording distinguishes a zero exit after deadline from ordinary exits`()
            async throws
        {
            let recorder = try WendyE2ERecorder(
                filePath: #filePath,
                function: #function,
                line: #line
            )
            let previousRecord =
                (try? String(contentsOfFile: recorder.recordPath, encoding: .utf8)) ?? ""
            let session = try await WendyE2ESession.begin(for: .current, recorder: recorder)
            let child = try await session.startProcess(
                executable: "/bin/sh",
                arguments: [
                    "-c",
                    "trap 'printf private-timeout-sentinel; exit 0' TERM; printf ready; while :; do :; done",
                ],
                timeoutSeconds: 0.15,
                terminationGraceSeconds: 1,
                recording: .privateCommand
            )
            _ = try await until(child, contains: "ready")
            let expired = try await child.wait(deadline: .now.advanced(by: .seconds(3)))
            #expect(
                expired.timedOut && expired.code == 0 && expired.signal == 0 && !expired.isSuccess
            )
            #expect(
                String(decoding: try await child.stdoutSnapshot(), as: UTF8.self)
                    == "readyprivate-timeout-sentinel"
            )
            for code in [0, 124] {
                let ordinary = try await session.startProcess(
                    executable: "/bin/sh",
                    arguments: ["-c", "exit \(code)"],
                    timeoutSeconds: 5,
                    recording: .privateCommand
                )
                let exit = try await ordinary.wait(deadline: .now.advanced(by: .seconds(2)))
                #expect(!exit.timedOut && exit.code == Int32(code))
            }
            let completeLog = try String(contentsOfFile: recorder.recordPath, encoding: .utf8)
            #expect(completeLog.hasPrefix(previousRecord))
            let log = String(completeLog.dropFirst(previousRecord.count))
            let statuses = log.split(separator: "\n").filter {
                $0.contains("- Termination status:")
            }
            #expect(statuses.count == 3)
            #expect(statuses[0].contains("exited(0); timedOut=true"))
            #expect(statuses[1].contains("exited(0); timedOut=false"))
            #expect(statuses[2].contains("exited(124); timedOut=false"))
            #expect(!log.contains("private-timeout-sentinel"))
            #expect(!log.contains("trap '"))
            #expect(
                !FileManager.default.fileExists(
                    atPath:
                        URL(fileURLWithPath: recorder.recordPath).deletingPathExtension().path
                        + ".sh.txt"
                )
            )
        }

        @Test
        func `exact child environment cannot replace the supervisor suite lease`() async throws {
            let missingChildLease = FileManager.default.temporaryDirectory
                .appendingPathComponent("wendy-child-lease-\(UUID().uuidString)").path
            #expect(!FileManager.default.fileExists(atPath: missingChildLease))
            let session = try await session()
            for mode in [WendyE2EProcessMode.pipes, .pty(rows: 45, columns: 140)] {
                try await session.withProcess(
                    executable: "/bin/sh",
                    arguments: [
                        "-c",
                        "test \"$WENDY_E2E_PROCESS_LEASE\" = \"$EXPECTED_CHILD_LEASE\" && printf child-environment",
                    ],
                    environment: [
                        "PATH": "/usr/bin:/bin", "WENDY_E2E_PROCESS_LEASE": missingChildLease,
                        "EXPECTED_CHILD_LEASE": missingChildLease,
                    ],
                    mode: mode,
                    timeoutSeconds: 5,
                    recording: .privateCommand
                ) { child in
                    let output = try await all(child)
                    let exit = try await child.wait(deadline: .now.advanced(by: .seconds(2)))
                    #expect(String(decoding: output, as: UTF8.self) == "child-environment")
                    #expect(exit.isSuccess)
                }
            }
        }

        @Test
        func `streaming delivers fifty two frames beyond the lifetime transcript limit`()
            async throws
        {
            let session = try await session()
            try await session.withProcess(
                executable: "/bin/sh",
                arguments: [
                    "-c",
                    "i=0; while test $i -lt 52; do IFS= read -r request || exit 3; dd if=/dev/zero bs=1024 count=64 2>/dev/null; printf e >&2; i=$((i+1)); done",
                ],
                capture: .streaming,
                timeoutSeconds: 15,
                recording: .privateCommand
            ) { child in
                var received = 0
                for _ in 0..<52 {
                    try await child.write(
                        Array("frame\n".utf8),
                        deadline: .now.advanced(by: .seconds(1))
                    )
                    let frame = try await exactly(child, count: 64 * 1024)
                    #expect(frame.allSatisfy { $0 == 0 })
                    received += frame.count
                }
                #expect(received == 52 * 64 * 1024 && received > 2 * 1024 * 1024)
                try await child.closeStdin()
                let exit = try await child.wait(deadline: .now.advanced(by: .seconds(2)))
                #expect(exit.isSuccess)
                #expect(try await child.stdoutSnapshot().isEmpty)
                let stderr = try await child.stderrSnapshot()
                #expect(stderr == [UInt8](repeating: 101, count: 52))
                #expect(try await child.consumeReadyStderr() == stderr)
                #expect(try await child.stderrSnapshot().isEmpty)
            }
        }

        @Test
        func `streaming stdout overflow keeps separate stderr diagnostics and reaps`() async throws
        {
            let session = try await session()
            let child = try await session.startProcess(
                executable: "/bin/sh",
                arguments: [
                    "-c",
                    "printf ready; IFS= read -r request; printf diagnostic >&2; dd if=/dev/zero bs=2048 count=1 2>/dev/null; sleep 20",
                ],
                capture: .streaming,
                timeoutSeconds: 5,
                terminationGraceSeconds: 0.05,
                transcriptLimit: 1024
            )
            _ = try await until(child, contains: "ready")
            try await child.write([10], deadline: .now.advanced(by: .seconds(1)))
            let expected = WendyE2ELiveProcessError.pendingOutputLimitExceeded(
                stream: "stdout",
                limit: 1024
            )
            do {
                _ = try await child.wait(deadline: .now.advanced(by: .seconds(3)))
                Issue.record("Unread stdout overflow was hidden")
            } catch let error as WendyE2ELiveProcessError { #expect(error == expected) }
            #expect(try await child.stdoutSnapshot().count == 1024)
            #expect(
                String(decoding: try await child.stderrSnapshot(), as: UTF8.self) == "diagnostic"
            )
            do { try await child.cleanup() } catch let error as WendyE2ELiveProcessError {
                #expect(error == expected)
            }
            absent(await child.pid)
        }

        @Test
        func `streaming stdout and stderr have independent pending byte budgets`() async throws {
            let session = try await session()
            try await session.withProcess(
                executable: "/bin/sh",
                arguments: [
                    "-c",
                    "printf ready; IFS= read -r request; dd if=/dev/zero bs=900 count=1 2>/dev/null; dd if=/dev/zero bs=900 count=1 1>&2 2>/dev/null; IFS= read -r done",
                ],
                capture: .streaming,
                timeoutSeconds: 5,
                transcriptLimit: 1024
            ) { child in
                _ = try await until(child, contains: "ready")
                try await child.write([10], deadline: .now.advanced(by: .seconds(1)))
                try await Task.sleep(for: .milliseconds(50))
                let stdout = try await child.stdoutSnapshot()
                let stderr = try await child.stderrSnapshot()
                #expect(stdout.count == 900 && stderr.count == 900)
                #expect(stdout.allSatisfy { $0 == 0 } && stderr.allSatisfy { $0 == 0 })
                #expect(try await child.consumeReadyStdout() == stdout)
                #expect(try await child.consumeReadyStderr() == stderr)
                #expect(try await child.consumeReadyStderr().isEmpty)
                try await child.write([10], deadline: .now.advanced(by: .seconds(1)))
                let exit = try await child.wait(deadline: .now.advanced(by: .seconds(2)))
                #expect(exit.isSuccess)
            }
        }

        @Test
        func `streaming stderr overflow fails even after all stdout is consumed`() async throws {
            let session = try await session()
            let child = try await session.startProcess(
                executable: "/bin/sh",
                arguments: [
                    "-c",
                    "dd if=/dev/zero bs=900 count=1 2>/dev/null; IFS= read -r request; dd if=/dev/zero bs=2048 count=1 1>&2 2>/dev/null; sleep 20",
                ],
                capture: .streaming,
                timeoutSeconds: 5,
                terminationGraceSeconds: 0.05,
                transcriptLimit: 1024
            )
            #expect(try await exactly(child, count: 900).allSatisfy { $0 == 0 })
            #expect(try await child.stdoutSnapshot().isEmpty)
            try await child.write([10], deadline: .now.advanced(by: .seconds(1)))
            let expected = WendyE2ELiveProcessError.pendingOutputLimitExceeded(
                stream: "stderr",
                limit: 1024
            )
            do {
                _ = try await child.wait(deadline: .now.advanced(by: .seconds(3)))
                Issue.record("Unread stderr overflow was hidden")
            } catch let error as WendyE2ELiveProcessError { #expect(error == expected) }
            let retained = try await child.stderrSnapshot()
            #expect(retained.count == 1024 && retained.allSatisfy { $0 == 0 })
            #expect(try await child.consumeReadyStderr() == retained)
            #expect(try await child.stderrSnapshot().isEmpty)
            do { try await child.cleanup() } catch let error as WendyE2ELiveProcessError {
                #expect(error == expected)
            }
            absent(await child.pid)
        }

        @Test
        func `streaming policy cannot weaken a terminal transcript bound`() async throws {
            let session = try await session()
            do {
                _ = try await session.startProcess(
                    executable: "/bin/sh",
                    mode: .pty(rows: 45, columns: 140),
                    capture: .streaming
                )
                Issue.record("PTY accepted a policy that discards its complete transcript")
            } catch let error as WendyE2ELiveProcessError {
                #expect(error == .invalidConfiguration)
            }
        }
    }
#endif
