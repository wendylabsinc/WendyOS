#if os(macOS) || os(Linux)
    import Foundation
    import Subprocess
    import Testing
    @testable import WendyE2ETesting
    #if os(macOS)
        import Darwin
    #else
        import Glibc
    #endif

    @Suite struct ConnectionObservationTests {
        private func scratch() throws -> URL {
            let root = FileManager.default.temporaryDirectory.appendingPathComponent(
                "connection-observer-" + UUID().uuidString
            )
            try FileManager.default.createDirectory(at: root, withIntermediateDirectories: false)
            return root
        }

        private func session(_ root: URL) async throws -> WendyE2ESession {
            let home = root.appendingPathComponent("private home")
            let work = home.appendingPathComponent("work")
            try FileManager.default.createDirectory(at: work, withIntermediateDirectories: true)
            try FileManager.default.createDirectory(
                at: home.appendingPathComponent("tmp"),
                withIntermediateDirectories: true
            )
            return try await .begin(
                for: .current,
                workingDirectory: work.path,
                env: [
                    "HOME": home.path, "PATH": root.path + ":$PATH",
                    "TMPDIR": home.appendingPathComponent("tmp").path,
                    "GOCOVERDIR": root.appendingPathComponent("coverage space").path,
                    "WENDY_AGENT_SOCKET": "must-not-reach-child",
                    "UNRELATED_SECRET": "must-not-reach-child",
                ]
            )
        }

        private func compile(_ root: URL) async throws -> URL {
            let compiler = try await WendyE2ESession.begin(
                for: .current,
                workingDirectory: root.path
            )
            let source = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
                .appendingPathComponent("Fixtures/ConnectionObservationChild.swift")
            let executable = root.appendingPathComponent("observation-child")
            let result = try await compiler.run(
                executable: "swiftc",
                arguments: [source.path, "-o", executable.path],
                timeoutSeconds: 30
            )
            try #require(result.status.isSuccess, Comment(rawValue: result.stderr))
            return executable
        }

        private func seed(
            _ cli: WendyE2ESession,
            text: String = #"{"future":{"keep":42},"auth":{}}"#
        ) throws {
            let home = URL(fileURLWithPath: cli.env["HOME"]!)
            let work = URL(fileURLWithPath: cli.workingDirectory!)
            try FileManager.default.createDirectory(
                at: home.appendingPathComponent(".wendy"),
                withIntermediateDirectories: true
            )
            try FileManager.default.createDirectory(
                at: work.appendingPathComponent("before-config"),
                withIntermediateDirectories: true
            )
            try Data(text.utf8).write(to: home.appendingPathComponent(".wendy/config.json"))
            try Data(text.utf8).write(to: work.appendingPathComponent("before-config/config.json"))
        }

        private func counts(_ cli: WendyE2ESession) throws -> [String: Int] {
            let bytes = try Data(
                contentsOf: URL(fileURLWithPath: cli.workingDirectory!).appendingPathComponent(
                    "network-observation.json"
                )
            )
            return try #require(try JSONSerialization.jsonObject(with: bytes) as? [String: Int])
        }

        @Test func `proves a handshake and closes only its listener`() throws {
            let first = try WendyE2ETCPConnectionObserver()
            let second = try WendyE2ETCPConnectionObserver()
            defer { second.close() }
            #expect(first.endpoint != second.endpoint)
            #expect(first.positiveControl == 1 && second.positiveControl == 1)
            #expect(try first.drain() == 0)
            #expect(try second.drain() == 0)
            first.close()
            first.close()
            #expect(throws: WendyE2EConnectionObservationError.self) { try first.drain() }
            #expect(try second.drain() == 0)
        }

        @Test func `preserves exact child context streams exit and two independent queues`()
            async throws
        {
            let root = try scratch()
            defer { try? FileManager.default.removeItem(at: root) }
            let executable = try await compile(root)
            let cli = try await session(root)
            let single = try await cli.runObservingConnections(
                executable: executable.path,
                arguments: ["primary", "127.0.0.1:1"]
            )
            #expect(single.status.terminationStatus == .exited(17))
            #expect(try counts(cli) == ["positiveControl": 1, "connections": 1])
            let signaled = try await cli.runObservingConnections(
                executable: executable.path,
                arguments: ["signal", "127.0.0.1:1"]
            )
            #expect(signaled.status.terminationSignal == SIGTERM && !signaled.timedOut)
            #expect(
                try String(contentsOfFile: cli.workingDirectory! + "/cli-exit", encoding: .utf8)
                    == "241"
            )
            #expect(try counts(cli) == ["positiveControl": 1, "connections": 0])
            for mode in ["none", "primary", "both", "default"] {
                try seed(cli)
                let result = try await cli.runObservingConnections(
                    executable: executable.path,
                    arguments: [mode, "127.0.0.1:1"],
                    savedDefault: true
                )
                #expect(result.machine == cli.machine)
                #expect(result.status.terminationStatus == .exited(17) && !result.timedOut)
                #expect(result.stdout == "sample stdout 🐧\n" && result.stderr == "sample stderr\n")
                #expect(
                    try counts(cli) == [
                        "positiveControl": 1, "connections": mode == "none" ? 0 : 1,
                        "defaultPositiveControl": 1, "defaultConnections": mode == "both" ? 1 : 0,
                    ]
                )
                let work = URL(fileURLWithPath: cli.workingDirectory!)
                #expect(
                    try String(contentsOf: work.appendingPathComponent("cli-exit"), encoding: .utf8)
                        == "17"
                )
                let details = try #require(
                    try JSONSerialization.jsonObject(
                        with: Data(contentsOf: work.appendingPathComponent("child-details.json"))
                    ) as? [String: Any]
                )
                #expect(details["stdinEOF"] as? Bool == true)
                if mode == "both" || mode == "default" {
                    #expect(details["snapshotEqual"] as? Bool == true)
                }
                let env = try #require(details["environment"] as? [String: String])
                var expectedKeys = Set([
                    "HOME", "PATH", "TMPDIR", "GOCOVERDIR", "WENDY_CONFIG_DIR", "WENDY_ANALYTICS",
                    "WENDY_NO_UPDATE_CHECK", "WENDY_SECRET_STORE", "CI", "NO_COLOR",
                ])
                #if os(macOS)
                    // CoreFoundation initializes this in the Swift fixture;
                    // it is absent from the environment passed to exec.
                    expectedKeys.insert("__CF_USER_TEXT_ENCODING")
                #endif
                #expect(Set(env.keys) == expectedKeys)
                let cwd = try #require(details["cwd"] as? String)
                #expect(
                    URL(fileURLWithPath: cwd).resolvingSymlinksInPath()
                        == work.resolvingSymlinksInPath()
                )
                #expect(
                    env["HOME"] == cli.env["HOME"] && env["GOCOVERDIR"] == cli.env["GOCOVERDIR"]
                )
                #expect(
                    env["PATH"]?.hasPrefix(root.path + ":") == true
                        && env["PATH"]?.contains("$PATH") == false
                )
                #expect(
                    env["TMPDIR"] == cli.env["TMPDIR"]
                        && env["WENDY_CONFIG_DIR"] == cli.env["HOME"]! + "/.wendy"
                )
                let config = try #require(
                    try JSONSerialization.jsonObject(
                        with: Data(
                            contentsOf: work.appendingPathComponent("before-config/config.json")
                        )
                    ) as? [String: Any]
                )
                #expect((config["future"] as? [String: Int]) == ["keep": 42])
            }
            // Persistent callers may guard many calls, then prove a deliberate
            // unguarded contact; draining neither consumes another queue nor
            // counts the listener's initial positive control.
            let listener = try WendyE2ETCPConnectionObserver()
            defer { listener.close() }
            for _ in 0..<7 {
                let result = try await cli.run(
                    executable: executable.path,
                    arguments: ["none", listener.endpoint],
                    timeoutSeconds: 3
                )
                #expect(result.status.terminationStatus == .exited(17))
                #expect(try listener.drain() == 0)
            }
            let contact = try await cli.run(
                executable: executable.path,
                arguments: ["primary", listener.endpoint],
                timeoutSeconds: 3
            )
            #expect(contact.status.terminationStatus == .exited(17))
            #expect(try listener.drain() == 1)
            #expect(try listener.drain() == 0)
        }

        @Test func `refuses authenticated or divergent snapshots before starting the child`()
            async throws
        {
            let root = try scratch()
            defer { try? FileManager.default.removeItem(at: root) }
            let cli = try await session(root)
            try seed(cli, text: #"{"auth":{"dev":{"token":"synthetic-only"}}}"#)
            await #expect(throws: WendyE2EConnectionObservationError.self) {
                try await cli.runObservingConnections(
                    executable: "/does-not-exist",
                    arguments: [],
                    savedDefault: true
                )
            }
            try seed(cli)
            try Data("{}".utf8).write(
                to: URL(fileURLWithPath: cli.workingDirectory!).appendingPathComponent(
                    "before-config/config.json"
                )
            )
            await #expect(throws: WendyE2EConnectionObservationError.self) {
                try await cli.runObservingConnections(
                    executable: "/does-not-exist",
                    arguments: [],
                    savedDefault: true
                )
            }
            #expect(!FileManager.default.fileExists(atPath: cli.workingDirectory! + "/cli-exit"))
        }

        @Test func `rejects another host or platform before invoking Wendy`() async throws {
            for machine in [
                WendyE2EMachine(id: "remote", name: "Remote", address: "127.0.0.1"),
                WendyE2EMachine(id: "wrong-os", name: "Wrong OS", os: .windows),
            ] {
                let cli = try await WendyE2ESession.begin(
                    for: machine,
                    workingDirectory: "/unused",
                    env: ["HOME": "/unused", "WENDY_E2E_CLI_BIN_DIR": ""]
                )
                #expect(!cli.supportsConnectionObservation)
                if try await cli.supportsProvisionedConnectionObservation() {
                    await #expect(throws: WendyConnectionObservationFailure.invalidRequest) {
                        try await cli.runObservingConnections(
                            executable: "bad\0command",
                            arguments: []
                        )
                    }
                    continue
                }
                await #expect(throws: WendyE2EConnectionObservationError.self) {
                    try await cli.runObservingConnections(
                        executable: "/does-not-exist",
                        arguments: []
                    )
                }
            }
        }

        @Test func `enforces the ten second deadline retains observation and reaps its child`()
            async throws
        {
            let root = try scratch()
            defer { try? FileManager.default.removeItem(at: root) }
            let executable = try await compile(root)
            let cli = try await session(root)
            let result = try await cli.runObservingConnections(
                executable: executable.path,
                arguments: ["timeout", "127.0.0.1:1"]
            )
            #expect(result.timedOut && result.status.terminationStatus == .exited(124))
            #expect(result.duration >= .seconds(10) && result.duration < .seconds(14))
            #expect(try counts(cli) == ["positiveControl": 1, "connections": 0])
            let pid = try #require(
                Int32(
                    String(
                        contentsOf: URL(fileURLWithPath: cli.workingDirectory!)
                            .appendingPathComponent("child-pid"),
                        encoding: .utf8
                    )
                )
            )
            #expect(kill(pid, 0) == -1 && errno == ESRCH)
        }
    }
#endif
