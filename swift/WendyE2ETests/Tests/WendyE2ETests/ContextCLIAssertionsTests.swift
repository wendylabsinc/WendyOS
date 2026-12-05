#if os(macOS) || os(Linux)
    import Foundation
    import Testing
    import WendyE2ETesting
    #if os(macOS)
        import Darwin
    #else
        import Glibc
    #endif

    @Suite struct ContextCLIAssertionsTests {
        @Test func `rejects disclosure before recording and retains queued contacts across calls`()
            async throws
        {
            let root = FileManager.default.temporaryDirectory.appendingPathComponent(
                "context-fixture-control-" + UUID().uuidString
            )
            defer { try? FileManager.default.removeItem(at: root) }
            let home = root.appendingPathComponent("home")
            let work = home.appendingPathComponent("work")
            let bin = root.appendingPathComponent("bin")
            try FileManager.default.createDirectory(at: work, withIntermediateDirectories: true)
            try FileManager.default.createDirectory(at: bin, withIntermediateDirectories: true)
            let recorder = try WendyE2ERecorder(
                filePath: #filePath,
                function: #function,
                line: #line
            )
            let cli = try await WendyE2ESession.begin(
                for: .current,
                workingDirectory: work.path,
                env: [
                    "HOME": home.path, "PATH": bin.path + ":$PATH", "TMPDIR": home.path,
                    "GOCOVERDIR": root.appendingPathComponent("coverage space").path,
                    "WENDY_AGENT_SOCKET": "not-the-fixture",
                    "UNRELATED_SECRET": "must-not-reach-child",
                ],
                recorder: recorder
            )
            let fixture = try ContextCLIAssertions.Fixture(cli)
            defer { fixture.close() }
            let executable = bin.appendingPathComponent("wendy")
            try FileManager.default.createSymbolicLink(
                at: executable,
                withDestinationURL: URL(fileURLWithPath: "/usr/bin/printf")
            )
            await #expect(throws: ContextCLIAssertions.Fixture.Failure.unsafeOutput) {
                try await fixture.run("alpha-API-SENTINEL")
            }
            for path in [
                recorder.recordPath,
                URL(fileURLWithPath: recorder.recordPath).deletingPathExtension().path + ".sh.txt",
            ] {
                if FileManager.default.fileExists(atPath: path) {
                    let recording = try String(contentsOfFile: path, encoding: .utf8)
                    #expect(!recording.contains("alpha-API-SENTINEL"))
                }
            }
            #expect(ContextCLIAssertions.Fixture.isSafe("public status"))
            #expect(!ContextCLIAssertions.Fixture.isSafe("beta-PEM-PRIVATE-SENTINEL"))
            #expect(!ContextCLIAssertions.Fixture.isSafe("-----BEGIN PRIVATE KEY-----"))
            #expect(!ContextCLIAssertions.Fixture.isSafe("\u{1b}[2J"))
            var unknown = try fixture.original
            let first = try fixture.object(Data(#"{"flag":true,"future":{"keep":42}}"#.utf8))
            let second = try fixture.object(Data(#"{"future":{"keep":42},"flag":true}"#.utf8))
            #expect(try ContextCLIAssertions.Fixture.equalJSON(first, second))
            #expect(
                try !ContextCLIAssertions.Fixture.equalJSON(
                    first,
                    ["flag": false, "future": ["keep": 42]]
                )
            )
            unknown["future"] = ["unknown": ["keep": 42]]
            try await fixture.write(unknown)
            try await fixture.expectConfig(unknown)
            await #expect(throws: ContextCLIAssertions.Fixture.Failure.changedConfiguration) {
                try await fixture.expectConfig(fixture.original)
            }
            try FileManager.default.removeItem(at: executable)
            let compiler = try await WendyE2ESession.begin(
                for: .current,
                workingDirectory: root.path
            )
            let source = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
                .deletingLastPathComponent()
                .appendingPathComponent(
                    "WendyE2ETestingTests/Fixtures/ConnectionObservationChild.swift"
                )
            let compiled = try await compiler.run(
                executable: "swiftc",
                arguments: [source.path, "-o", executable.path],
                timeoutSeconds: 30
            )
            try #require(compiled.status.isSuccess, Comment(rawValue: compiled.stderr))
            for stream in ["stdout", "stderr"] {
                let expectedExit = stream == "stderr" ? 1 : 0
                do {
                    _ = try await fixture.run(
                        "utf8-invalid-" + stream,
                        fixture.endpoint,
                        exit: expectedExit
                    )
                    Issue.record("malformed \(stream) was accepted")
                } catch WendyOwnedProcessError.invalidUTF8(
                    let observed,
                    let code,
                    let signal,
                    let timedOut
                ) {
                    #expect(
                        observed == stream && code == Int32(expectedExit) && signal == 0
                            && !timedOut
                    )
                }
                let valid = try await fixture.run(
                    "utf8-valid-" + stream,
                    fixture.endpoint,
                    exit: expectedExit
                )
                if stream == "stdout" {
                    #expect(valid.stdout == "\u{fffd}")
                } else {
                    #expect(
                        valid.stderr
                            == "provide a context name when not running interactively\n\u{fffd}"
                    )
                }
            }
            for _ in 0..<7 {
                _ = try await fixture.run("none", fixture.endpoint, "--success")
                #expect(try await fixture.observe() == 0)
            }
            let details = try fixture.object(
                Data(contentsOf: work.appendingPathComponent("child-details.json"))
            )
            #expect(details["stdinEOF"] as? Bool == true)
            let env = try #require(details["environment"] as? [String: String])
            #expect(env["GOCOVERDIR"] == cli.env["GOCOVERDIR"])
            #expect(
                env["PATH"]?.hasPrefix(bin.path + ":") == true
                    && env["PATH"]?.contains("$PATH") == false
            )
            #expect(env["WENDY_AGENT_SOCKET"] == nil && env["UNRELATED_SECRET"] == nil)
            #expect(env["WENDY_CONFIG_DIR"] == fixture.directory.path)
            #expect(
                env["WENDY_SECRET_STORE"] == "file" && env["CI"] == "1" && env["NO_COLOR"] == "1"
            )
            let started = ContinuousClock.now
            await #expect(throws: ContextCLIAssertions.Fixture.Failure.deadlineExceeded) {
                try await fixture.run("timeout", fixture.endpoint, exit: 124)
            }
            #expect(
                started.duration(to: .now) >= .seconds(8)
                    && started.duration(to: .now) < .seconds(12)
            )
            let timedOutPID = try #require(
                Int32(String(contentsOf: work.appendingPathComponent("child-pid"), encoding: .utf8))
            )
            #expect(kill(timedOutPID, 0) == -1 && errno == ESRCH)
            _ = try await fixture.run("primary", fixture.endpoint, "--success")
            #expect(try await fixture.observe() == 1)
            #expect(try await fixture.observe() == 1)
            await #expect(throws: ContextCLIAssertions.Fixture.Failure.endpointContacts(1)) {
                try await fixture.finish()
            }
            let pid = try #require(
                Int32(String(contentsOf: work.appendingPathComponent("child-pid"), encoding: .utf8))
            )
            #expect(kill(pid, 0) == -1 && errno == ESRCH)
        }
    }
#endif
