#if os(macOS) || os(Linux)
    import Foundation
    import Testing
    import Subprocess
    @testable import WendyE2ETesting
    #if os(macOS)
        import Darwin
    #else
        import Glibc
    #endif

    @Suite struct OwnedProcessTests {
        private func scratch() throws -> URL {
            let directory = FileManager.default.temporaryDirectory.appendingPathComponent(
                "owned-process-test-" + UUID().uuidString
            )
            try FileManager.default.createDirectory(
                at: directory,
                withIntermediateDirectories: false
            )
            return directory
        }

        @Test func publicArgvAndPrivateRecording() async throws {
            let dir = try scratch()
            defer { try? FileManager.default.removeItem(at: dir) }
            let recorder = try WendyE2ERecorder(
                filePath: #filePath,
                function: #function,
                line: #line
            )
            let session = try await WendyE2ESession.begin(
                for: .current,
                workingDirectory: dir.path,
                env: ["SESSION_MARK": "inherited", "SESSION_TOKEN": "session-canary"],
                recorder: recorder
            )
            let literal = "public argument ' ; $(false)"
            let output = try await session.run(
                executable: "/usr/bin/printf",
                arguments: ["%s", literal],
                timeoutSeconds: 2
            )
            #expect(output.status.isSuccess && output.stdout == literal && output.stderr.isEmpty)
            let context = try await session.run(
                executable: "/bin/sh",
                arguments: ["-c", #"printf %s "$SESSION_MARK"; pwd -P >&2; exit 7"#],
                timeoutSeconds: 2
            )
            #expect(context.status.terminationStatus == .exited(7))
            #expect(context.stdout == "inherited")
            let observed = try FileManager.default.attributesOfItem(
                atPath: context.stderr.trimmingCharacters(in: .newlines)
            )
            let expected = try FileManager.default.attributesOfItem(atPath: dir.path)
            #expect(
                observed[.systemFileNumber] as? NSNumber == expected[.systemFileNumber] as? NSNumber
            )
            #expect(observed[.systemNumber] as? NSNumber == expected[.systemNumber] as? NSNumber)

            let privateOutput = try await session.run(
                executable: "/bin/sh",
                arguments: [
                    "-c",
                    #"test -z "$SESSION_MARK" && printf %s "$MARK" && printf private-stderr >&2"#,
                ],
                environment: ["MARK": "raw-private-value"],
                timeoutSeconds: 2,
                recording: .privateCommand
            )
            #expect(
                privateOutput.stdout == "raw-private-value"
                    && privateOutput.stderr == "private-stderr"
            )
            let log = try String(contentsOfFile: recorder.recordPath, encoding: .utf8)
            #expect(
                log.contains("/usr/bin/printf") && log.contains(literal)
                    && log.contains("<private>")
            )
            let script = try String(
                contentsOfFile: URL(fileURLWithPath: recorder.recordPath).deletingPathExtension()
                    .path + ".sh.txt",
                encoding: .utf8
            )
            for text in [log, script] {
                #expect(
                    !text.contains("raw-private-value") && !text.contains("private-stderr")
                        && !text.contains("session-canary")
                )
            }
        }

        @Test func publicFailureRedactsBeforeShellQuoting() async throws {
            let token = "synthetic' split-canary"
            let recorder = try WendyE2ERecorder(
                filePath: #filePath,
                function: #function,
                line: #line
            )
            let session = try await WendyE2ESession.begin(
                for: .current,
                env: ["SESSION_TOKEN": token],
                recorder: recorder
            )
            let result = try await session.run(
                executable: "/bin/sh",
                arguments: ["-c", "exit 7", token],
                environment: ["SAMPLE_TOKEN": token],
                timeoutSeconds: 2
            )
            do {
                try result.requireSuccess()
                Issue.record("Expected a nonzero command exit")
            } catch {
                #expect(!String(describing: error).contains("split-canary"))
                #expect(String(describing: error).contains("/bin/sh"))
            }
            let script =
                URL(fileURLWithPath: recorder.recordPath).deletingPathExtension().path + ".sh.txt"
            for file in [recorder.recordPath, script] {
                let text = try String(contentsOfFile: file, encoding: .utf8)
                #expect(!text.contains("split-canary"))
            }
        }

        @Test func deadlineKeepsPartialStreamsAndReapsGroup() async throws {
            let session = try await WendyE2ESession.begin(for: .current)
            let result = try await session.run(
                executable: "/bin/sh",
                arguments: ["-c", #"sleep 30 & printf %s "$!"; printf partial >&2; wait"#],
                timeoutSeconds: 1
            )
            #expect(result.timedOut && result.status.terminationStatus == .exited(124))
            #expect(result.stderr == "partial\nE2E command timed out after 1 seconds\n")
            let child = try #require(Int32(result.stdout))
            #expect(kill(child, 0) == -1 && errno == ESRCH)
            let real124 = try await session.run(
                executable: "/bin/sh",
                arguments: ["-c", "exit 124"],
                timeoutSeconds: 2
            )
            #expect(!real124.timedOut && real124.status.terminationStatus == .exited(124))
            let signal = try await session.run(
                executable: "/bin/sh",
                arguments: ["-c", "kill -TERM $$"],
                timeoutSeconds: 2
            )
            #expect(signal.status.exitCode == nil && signal.status.terminationSignal == SIGTERM)
        }

        @Test func leaderExitDrainsBackgroundChildWithOpenPipes() async throws {
            let dir = try scratch()
            defer { try? FileManager.default.removeItem(at: dir) }
            let session = try await WendyE2ESession.begin(for: .current, workingDirectory: dir.path)
            async let peer = session.run(
                executable: "/bin/sh",
                arguments: ["-c", "echo ready > peer-ready; while ! test -f release; do sleep .05; done; printf alive"],
                timeoutSeconds: 8
            )
            let ready = dir.appendingPathComponent("peer-ready")
            let deadline = ContinuousClock.now.advanced(by: .seconds(3))
            while !FileManager.default.fileExists(atPath: ready.path), ContinuousClock.now < deadline {
                try await Task.sleep(for: .milliseconds(10))
            }
            try #require(FileManager.default.fileExists(atPath: ready.path))
            let result = try await session.run(
                executable: "/bin/sh",
                arguments: ["-c", #"sleep 30 & printf %s "$!"; exit 9"#],
                timeoutSeconds: 5
            )
            #expect(!result.timedOut && result.status.terminationStatus == .exited(9))
            #expect(result.duration < .seconds(3))
            let pid = try #require(Int32(result.stdout))
            #expect(kill(pid, 0) == -1 && errno == ESRCH)
            try Data().write(to: dir.appendingPathComponent("release"))
            let peerResult = try await peer
            #expect(peerResult.status.isSuccess && peerResult.stdout == "alive")
        }

        @Test func exactEnvironmentAndExecutableNameInSpacedDirectory() async throws {
            let root = try scratch()
            defer { try? FileManager.default.removeItem(at: root) }
            let dir = root.appendingPathComponent("test home")
            try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: false)
            try FileManager.default.createSymbolicLink(
                at: dir.appendingPathComponent("status=ready"),
                withDestinationURL: URL(fileURLWithPath: "/usr/bin/false")
            )
            let session = try await WendyE2ESession.begin(
                for: .current,
                workingDirectory: dir.path,
                env: ["HOME": dir.path]
            )
            let cwd = try await session.run(executable: "/bin/pwd", timeoutSeconds: 2)
            #expect(cwd.status.isSuccess && cwd.stdout.hasSuffix("/test home\n"))
            #expect(
                !FileManager.default.fileExists(atPath: root.appendingPathComponent("test").path)
            )
            let result = try await session.run(
                executable: "./status=ready",
                environment: [:],
                timeoutSeconds: 2
            )
            #expect(result.status.exitCode == 1 && result.stdout.isEmpty && result.stderr.isEmpty)
            let env = try await session.run(
                executable: "/usr/bin/env",
                environment: [:],
                timeoutSeconds: 2
            )
            #expect(env.status.isSuccess && env.stdout.isEmpty)
        }

        @Test func cancellationWaitsForLeaderAndChild() async throws {
            let dir = try scratch()
            defer { try? FileManager.default.removeItem(at: dir) }
            let session = try await WendyE2ESession.begin(for: .current, workingDirectory: dir.path)
            let task = Task {
                try await session.run(
                    executable: "/bin/sh",
                    arguments: ["-c", #"sleep 30 & echo "$$ $!" > pids; wait"#],
                    timeoutSeconds: 20
                )
            }
            let deadline = ContinuousClock.now.advanced(by: .seconds(3))
            var pids: [Int32] = []
            while pids.count != 2 && ContinuousClock.now < deadline {
                let text = try? String(
                    contentsOf: dir.appendingPathComponent("pids"),
                    encoding: .utf8
                )
                pids = (text ?? "").split(whereSeparator: \.isWhitespace).compactMap { Int32($0) }
                try await Task.sleep(for: .milliseconds(10))
            }
            task.cancel()
            await #expect(throws: CancellationError.self) { try await task.value }
            try #require(pids.count == 2)
            for pid in pids { #expect(kill(pid, 0) == -1 && errno == ESRCH) }
        }
    }
#endif
