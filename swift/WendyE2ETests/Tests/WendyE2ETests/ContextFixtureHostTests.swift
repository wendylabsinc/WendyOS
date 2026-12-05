#if os(macOS) || os(Linux)
    import Foundation
    import Testing
    import WendyE2ETesting
    #if os(macOS)
        import Darwin
    #else
        import Glibc
    #endif

    @Suite(.serialized) struct ContextFixtureHostTests {
        @Test func `private host retains one listener files and strict streams across calls`()
            async throws
        {
            let root = FileManager.default.temporaryDirectory.appendingPathComponent(
                "context-host-" + UUID().uuidString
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
                    "HOME": home.path, "PATH": bin.path + ":/usr/bin:/bin", "TMPDIR": home.path,
                    "GOCOVERDIR": root.appendingPathComponent("coverage space").path,
                    "UNRELATED_SECRET": "must-not-reach-child", "WENDY_AGENT_SOCKET": "wrong-agent",
                ],
                recorder: recorder
            )
            let compiler = try await WendyE2ESession.begin(for: .current)
            let source = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
                .deletingLastPathComponent()
                .appendingPathComponent(
                    "WendyE2ETestingTests/Fixtures/ConnectionObservationChild.swift"
                )
            try await compiler.run(
                executable: "swiftc",
                arguments: [source.path, "-o", bin.appendingPathComponent("wendy").path],
                timeoutSeconds: 30
            ).requireSuccess()
            let tool = URL(fileURLWithPath: try WendyE2ESession.processRunnerPath())
                .deletingLastPathComponent()
                .appendingPathComponent("swift-e2e-testing")
            let process = try await cli.startProcess(
                executable: tool.path,
                arguments: ["_context-fixture"],
                timeoutSeconds: 30,
                recording: .privateCommand
            )
            let (host, ready) = try await RemoteContextFixture.handshake(process)
            do {
                let endpoint = try #require(ready.endpoint)
                let pid = try #require(ready.pid)
                #expect(ready.positiveControl == 1 && kill(pid, 0) == 0)
                let fixture = try ContextCLIAssertions.Fixture(cli, host: host, endpoint: endpoint)
                _ = try await host.call(
                    ContextFixtureRequest(
                        "seed",
                        bytes: JSONSerialization.data(withJSONObject: fixture.original)
                    )
                )
                var config = try fixture.original
                config["future"] = ["unknown": ["keep": 42], "enabled": true] as [String: Any]
                try await fixture.write(config)
                try await fixture.expectConfig(config)
                let before = try await fixture.snapshot()
                for _ in 0..<7 {
                    _ = try await fixture.run("none", endpoint, "--success")
                    #expect(try await fixture.observe() == 0)
                    #expect(try await fixture.snapshot() == before)
                }
                for stream in ["stdout", "stderr"] {
                    do {
                        _ = try await fixture.run(
                            "utf8-invalid-" + stream,
                            endpoint,
                            exit: stream == "stderr" ? 1 : 0
                        )
                        Issue.record("invalid UTF-8 accepted")
                    } catch WendyOwnedProcessError.invalidUTF8(
                        let observed,
                        let code,
                        let signal,
                        let timedOut
                    ) {
                        #expect(
                            observed == stream && code == (stream == "stderr" ? 1 : 0)
                                && signal == 0 && !timedOut
                        )
                    }
                    _ = try await fixture.run(
                        "utf8-valid-" + stream,
                        endpoint,
                        exit: stream == "stderr" ? 1 : 0
                    )
                }
                await #expect(throws: ContextCLIAssertions.Fixture.Failure.unsafeOutput) {
                    try await fixture.run("disclose", endpoint)
                }
                let details = try fixture.object(
                    Data(contentsOf: work.appendingPathComponent("child-details.json"))
                )
                #expect(details["stdinEOF"] as? Bool == true)
                let env = try #require(details["environment"] as? [String: String])
                #expect(env["GOCOVERDIR"] == cli.env["GOCOVERDIR"])
                #expect(env["WENDY_AGENT_SOCKET"] == nil && env["UNRELATED_SECRET"] == nil)
                _ = try await fixture.run("primary", endpoint, "--success")
                #expect(try await fixture.observe() == 1)
                #expect(try await fixture.observe() == 1)
                await #expect(throws: ContextCLIAssertions.Fixture.Failure.endpointContacts(1)) {
                    try await fixture.finish()
                }
                await #expect(throws: ContextCLIAssertions.Fixture.Failure.endpointContacts(1)) {
                    try await fixture.shutdown()
                }
                #expect(kill(pid, 0) == -1 && errno == ESRCH)
                let childPID = try #require(
                    Int32(
                        String(
                            contentsOf: work.appendingPathComponent("child-pid"),
                            encoding: .utf8
                        )
                    )
                )
                #expect(kill(childPID, 0) == -1 && errno == ESRCH)
                let recording = try String(contentsOfFile: recorder.recordPath, encoding: .utf8)
                #expect(
                    !recording.contains("alpha-API-SENTINEL")
                        && !recording.contains("must-not-reach-child")
                )
            } catch {
                try await host.close()
                throw error
            }
        }

        @Test func `host EOF closes listener without requiring a final command`() async throws {
            let root = FileManager.default.temporaryDirectory.appendingPathComponent(
                "context-eof-" + UUID().uuidString
            )
            defer { try? FileManager.default.removeItem(at: root) }
            let cli = try await WendyE2ESession.begin(
                for: .current,
                workingDirectory: root.path + "/work",
                env: ["HOME": root.path]
            )
            let tool = URL(fileURLWithPath: try WendyE2ESession.processRunnerPath())
                .deletingLastPathComponent().appendingPathComponent("swift-e2e-testing")
            let process = try await cli.startProcess(
                executable: tool.path,
                arguments: ["_context-fixture"],
                timeoutSeconds: 5,
                recording: .privateCommand
            )
            let (host, ready) = try await RemoteContextFixture.handshake(process)
            let pid = try #require(ready.pid)
            try await host.close()
            #expect(kill(pid, 0) == -1 && errno == ESRCH)
            #expect(!FileManager.default.fileExists(atPath: root.path + "/.wendy"))
        }

        @Test func `host rejects existing configuration before owning any file`() async throws {
            let root = FileManager.default.temporaryDirectory.appendingPathComponent(
                "context-existing-" + UUID().uuidString
            )
            defer { try? FileManager.default.removeItem(at: root) }
            let directory = root.appendingPathComponent(".wendy")
            try FileManager.default.createDirectory(
                at: directory,
                withIntermediateDirectories: true
            )
            let preserved = Data("foreign fixture state".utf8)
            try preserved.write(to: directory.appendingPathComponent("config.json"))
            let cli = try await WendyE2ESession.begin(
                for: .current,
                workingDirectory: root.path + "/work",
                env: ["HOME": root.path]
            )
            let tool = URL(fileURLWithPath: try WendyE2ESession.processRunnerPath())
                .deletingLastPathComponent().appendingPathComponent("swift-e2e-testing")
            let result = try await cli.run(
                executable: tool.path,
                arguments: ["_context-fixture"],
                timeoutSeconds: 3,
                recording: .privateCommand
            )
            #expect(result.status.exitCode == 1 && result.stdout.isEmpty && !result.timedOut)
            #expect(
                try Data(contentsOf: directory.appendingPathComponent("config.json")) == preserved
            )
            #expect(
                try FileManager.default.contentsOfDirectory(atPath: directory.path) == [
                    "config.json"
                ]
            )
        }
    }
#endif
