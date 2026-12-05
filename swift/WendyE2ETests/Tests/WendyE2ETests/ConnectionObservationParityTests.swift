#if os(macOS) || os(Linux)
    import Foundation
    import Testing
    import WendyE2ETesting
    #if os(macOS)
        import Darwin
    #else
        import Glibc
    #endif

    @Suite(.serialized) struct ConnectionObservationParityTests {
        private let inert = #"{"future":{"keep":42},"auth":{}}"#

        private func scratch() throws -> URL {
            let root = FileManager.default.temporaryDirectory.appendingPathComponent(
                "observer-parity-' " + UUID().uuidString
            )
            try FileManager.default.createDirectory(
                at: root,
                withIntermediateDirectories: false,
                attributes: [.posixPermissions: 0o700]
            )
            return root
        }

        private func compile(_ root: URL) async throws -> String {
            let source = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
                .deletingLastPathComponent()
                .appendingPathComponent(
                    "WendyE2ETestingTests/Fixtures/ConnectionObservationChild.swift"
                )
            let compiler = try await WendyE2ESession.begin(for: .current)
            let path = root.appendingPathComponent("observation-child").path
            try await compiler.run(
                executable: "swiftc",
                arguments: [source.path, "-o", path],
                timeoutSeconds: 30
            ).requireSuccess()
            return path
        }

        private func session(
            _ root: URL,
            remote: Bool = false,
            tools: String? = nil,
            coverage: String = "coverage one"
        ) async throws -> WendyE2ESession {
            let home = root.appendingPathComponent("home").path
            var env = [
                "HOME": home, "PATH": "/usr/bin:/bin:/usr/sbin:/sbin", "TMPDIR": home + "/tmp",
                "GOCOVERDIR": root.appendingPathComponent(coverage).path,
                "UNRELATED_SECRET": "must-not-reach-child", "WENDY_AGENT_SOCKET": "wrong-agent",
            ]
            if let tools {
                env["WENDY_E2E_CLI_BIN_DIR"] = tools
                env["PATH"] = tools + ":" + env["PATH"]!
            }
            return try await .begin(
                for: remote
                    ? WendyE2EMachine(
                        id: "observer-ssh",
                        name: "Private SSH",
                        address: "localhost",
                        isLocal: false
                    ) : .current,
                workingDirectory: home + "/work",
                env: env
            )
        }

        private func seed(_ cli: WendyE2ESession) async throws {
            try await cli.sh(
                "mkdir -p \"$HOME/.wendy\" before-config; printf '%s' \(LocalCLIAssertions.quote(inert)) > \"$HOME/.wendy/config.json\"; cp \"$HOME/.wendy/config.json\" before-config/config.json"
            )
        }

        private func counts(_ cli: WendyE2ESession) async throws -> [String: Int] {
            let text = try await LocalCLIAssertions.read(cli, path: "network-observation.json")
            return try #require(
                JSONSerialization.jsonObject(with: Data(text.utf8)) as? [String: Int]
            )
        }

        private func packet(
            _ cli: WendyE2ESession,
            executable: String,
            arguments: [String],
            saved: Bool
        ) async throws -> WendyConnectionObservationOutcome {
            let tool = URL(fileURLWithPath: try WendyE2ESession.processRunnerPath())
                .deletingLastPathComponent().appendingPathComponent("swift-e2e-testing").path
            let request = try JSONEncoder().encode(
                WendyConnectionObservationRequest(
                    executable: executable,
                    arguments: arguments,
                    savedDefault: saved
                )
            )
            return try await cli.withProcess(
                executable: tool,
                arguments: ["_observe-connections"],
                timeoutSeconds: 20,
                recording: .privateCommand
            ) { process in
                let deadline = ContinuousClock.now.advanced(by: .seconds(18))
                try await process.write(Array(request), deadline: deadline)
                try await process.closeStdin()
                var bytes = Data()
                while let chunk = try await process.readStdout(deadline: deadline) {
                    bytes.append(contentsOf: chunk)
                }
                #expect(try await process.wait(deadline: deadline).isSuccess)
                #expect(try await process.stderrSnapshot().isEmpty)
                return try JSONDecoder().decode(WendyConnectionObservationOutcome.self, from: bytes)
            }
        }

        private func originalCounter() throws -> String {
            // Execute the retained original, not a second hand-maintained oracle.
            let file = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
                .appendingPathComponent("LocalCLIAssertions.swift")
            let source = try String(contentsOf: file, encoding: .utf8)
            let start = try #require(
                source.range(of: "private static let networkCounter = \"\"\"\n")
            )
            let end = try #require(source[start.upperBound...].range(of: "        \"\"\""))
            let body = String(source[start.upperBound..<end.lowerBound])
            try #require(
                !body.contains("\\"),
                "Baseline extraction requires a literal without Swift escapes"
            )
            return body.split(separator: "\n", omittingEmptySubsequences: false).map {
                String($0.dropFirst(8))
            }.joined(separator: "\n")
        }

        @Test func `abandoned one shot input fails before opening a listener or running a command`()
            async throws
        {
            let root = try scratch()
            defer { try? FileManager.default.removeItem(at: root) }
            let cli = try await session(root)
            let tool = URL(fileURLWithPath: try WendyE2ESession.processRunnerPath())
                .deletingLastPathComponent().appendingPathComponent("swift-e2e-testing").path
            let start = ContinuousClock.now
            try await cli.withProcess(
                executable: tool,
                arguments: ["_observe-connections"],
                timeoutSeconds: 10,
                recording: .privateCommand
            ) { process in
                try await process.write([123], deadline: .now.advanced(by: .seconds(1)))
                var bytes = Data()
                while let chunk = try await process.readStdout(
                    deadline: .now.advanced(by: .seconds(8))
                ) { bytes.append(contentsOf: chunk) }
                #expect(
                    start.duration(to: .now) >= .seconds(5)
                        && start.duration(to: .now) < .seconds(8)
                )
                let outcome = try JSONDecoder().decode(
                    WendyConnectionObservationOutcome.self,
                    from: bytes
                )
                #expect(throws: WendyConnectionObservationFailure.invalidRequest) {
                    try outcome.result(machine: .current)
                }
                #expect(try await process.wait(deadline: .now.advanced(by: .seconds(1))).isSuccess)
                try await cli.sh(
                    "test ! -e child-pid && test ! -e network-observation.json && test ! -e cli-exit"
                )
            }
        }

        private func peer(_ process: WendyE2ELiveProcess) async throws -> (Int32, String) {
            var bytes: [UInt8] = []
            while !bytes.contains(10) {
                bytes += try #require(
                    await process.readStdout(deadline: .now.advanced(by: .seconds(3)))
                )
            }
            let value = try #require(
                JSONSerialization.jsonObject(with: Data(bytes)) as? [String: Any]
            )
            return (
                try #require(value["pid"] as? Int32), try #require(value["endpoint"] as? String)
            )
        }

        private func probe(
            _ cli: WendyE2ESession,
            executable: String,
            endpoint: String
        ) async throws {
            let command = ([executable, "probe-peer", endpoint]).map(LocalCLIAssertions.quote)
                .joined(separator: " ")
            try await cli.sh(command) { result in
                try result.requireSuccess()
                #expect(result.stdout == "peer-alive\n" && result.stderr.isEmpty)
            }
        }

        @Test(
            .disabled(
                if: ProcessInfo.processInfo.environment["WENDY_E2E_OBSERVER_PARITY_CONTROLS"]
                    != "1",
                "Opt-in original Python comparison only; native consumers do not require Python."
            )
        )
        func
            `original and native one shot counters retain queues state and distinct failure kinds`()
            async throws
        {
            let root = try scratch()
            defer { try? FileManager.default.removeItem(at: root) }
            let executable = try await compile(root)
            let original = try originalCounter()
            let control = try await session(root.appendingPathComponent("peer"))
            try await control.withProcess(
                executable: executable,
                arguments: ["peer", "unused"],
                timeoutSeconds: 90
            ) { sidecar in
                let (peerPID, endpoint) = try await peer(sidecar)
                for mode in [
                    "primary-single", "none", "primary", "both", "secondary", "exit-23", "exit-one",
                    "signal", "missing", "partial-timeout",
                ] {
                    let saved = mode != "primary-single"
                    let childMode = saved ? mode : "primary"
                    var observations: [[String: Int]] = []
                    for native in [false, true] {
                        let cli = try await session(
                            root.appendingPathComponent(mode + (native ? "-native" : "-original"))
                        )
                        try await seed(cli)
                        let child = mode == "missing" ? root.path + "/absent" : executable
                        if native {
                            let outcome = try await packet(
                                cli,
                                executable: child,
                                arguments: [childMode, "127.0.0.1:1"],
                                saved: saved
                            )
                            if mode == "missing" {
                                #expect(throws: WendyConnectionObservationFailure.missingExecutable)
                                { try outcome.result(machine: .current) }
                            } else {
                                let result = try outcome.result(machine: .current)
                                #expect(result.timedOut == (mode == "partial-timeout"))
                                if mode == "partial-timeout" {
                                    #expect(
                                        result.status.exitCode == 124
                                            && result.stdout == "partial stdout\n"
                                            && result.stderr.contains("partial stderr\n")
                                    )
                                } else if mode == "signal" {
                                    #expect(result.status.terminationSignal == SIGTERM)
                                } else {
                                    #expect(
                                        result.status.exitCode
                                            == (mode == "exit-one"
                                                ? 1 : mode == "exit-23" ? 23 : 17)
                                    )
                                    #expect(
                                        result.stdout == "sample stdout 🐧\n"
                                            && result.stderr == "sample stderr\n"
                                    )
                                }
                            }
                        } else {
                            var env = cli.env.filter {
                                ["HOME", "PATH", "TMPDIR", "GOCOVERDIR"].contains($0.key)
                            }
                            env["WENDY_CONFIG_DIR"] = cli.env["HOME"]! + "/.wendy"
                            env.merge(
                                [
                                    "WENDY_ANALYTICS": "false", "WENDY_NO_UPDATE_CHECK": "1",
                                    "WENDY_SECRET_STORE": "file", "CI": "1", "NO_COLOR": "1",
                                ],
                                uniquingKeysWith: { _, new in new }
                            )
                            let result = try await cli.run(
                                executable: "/usr/bin/python3",
                                arguments: ["-I", "-c", original]
                                    + (saved ? ["--saved-default"] : []) + [
                                        child, childMode, "127.0.0.1:1",
                                    ],
                                environment: env,
                                timeoutSeconds: 14,
                                recording: .privateCommand
                            )
                            #expect(!result.timedOut)
                            #expect(
                                result.status.exitCode
                                    == (["missing", "partial-timeout"].contains(mode)
                                        ? 1
                                        : mode == "signal"
                                            ? 241
                                            : mode == "exit-one" ? 1 : mode == "exit-23" ? 23 : 17)
                            )
                            if !["missing", "partial-timeout", "signal"].contains(mode) {
                                #expect(
                                    result.stdout == "sample stdout 🐧\n"
                                        && result.stderr == "sample stderr\n"
                                )
                            }
                        }
                        let count = try await counts(cli)
                        observations.append(count)
                        if mode != "missing" {
                            try await cli.sh(
                                "if kill -0 \"$(cat child-pid)\" 2>/dev/null; then exit 1; fi"
                            )
                        }
                        try await cli.sh(
                            "cmp \"$HOME/.wendy/config.json\" before-config/config.json"
                        )
                        try await probe(control, executable: executable, endpoint: endpoint)
                        #expect(kill(peerPID, 0) == 0)
                    }
                    #expect(observations[0] == observations[1])
                    var expected = [
                        "positiveControl": 1,
                        "connections": ["primary", "both"].contains(childMode) ? 1 : 0,
                    ]
                    if saved {
                        expected.merge(
                            [
                                "defaultPositiveControl": 1,
                                "defaultConnections": ["both", "secondary"].contains(mode) ? 1 : 0,
                            ],
                            uniquingKeysWith: { _, new in new }
                        )
                    }
                    #expect(observations[1] == expected)
                    print("{\"observerParity\":\"\(mode)\",\"peerSurvived\":true}")
                }
                try await sidecar.closeStdin()
                #expect(try await sidecar.wait(deadline: .now.advanced(by: .seconds(3))).isSuccess)
                #expect(kill(peerPID, 0) == -1 && errno == ESRCH)
            }
        }

        @Test(
            .disabled(
                if: ProcessInfo.processInfo.environment["WENDY_E2E_OBSERVER_SSH_CONTROLS"] != "1",
                "Requires the already-qualified localhost foreground OpenSSH route."
            )
        )
        func `provisioned SSH observes on its CLI host and leaves an owned peer serving`()
            async throws
        {
            let root = try scratch()
            defer { try? FileManager.default.removeItem(at: root) }
            let executable = try await compile(root)
            let tools = root.appendingPathComponent("target tools")
            try FileManager.default.createDirectory(at: tools, withIntermediateDirectories: false)
            let products = URL(fileURLWithPath: try WendyE2ESession.processRunnerPath())
                .deletingLastPathComponent()
            for name in ["swift-e2e-testing", "wendy-e2e-process"] {
                try FileManager.default.copyItem(
                    at: products.appendingPathComponent(name).resolvingSymlinksInPath(),
                    to: tools.appendingPathComponent(name)
                )
            }
            // A provisioned normal run must not fall through to Python.
            try FileManager.default.createSymbolicLink(
                at: tools.appendingPathComponent("python3"),
                withDestinationURL: URL(fileURLWithPath: "/usr/bin/false")
            )
            let control = try await session(root.appendingPathComponent("ssh-peer"), remote: true)
            let sidecar = try await control.startSSHTransport(
                executable: executable,
                arguments: ["peer", "unused"],
                timeoutSeconds: 90
            )
            do {
                let (peerPID, endpoint) = try await peer(sidecar)
                if let old = ProcessInfo.processInfo.environment["WENDY_E2E_OBSERVER_OLD_TOOLS_DIR"]
                {
                    let fallback = root.appendingPathComponent("old fallback bin")
                    try FileManager.default.createDirectory(
                        at: fallback,
                        withIntermediateDirectories: false
                    )
                    for name in ["swift-e2e-testing", "wendy-e2e-process"] {
                        try FileManager.default.createSymbolicLink(
                            at: fallback.appendingPathComponent(name),
                            withDestinationURL: URL(fileURLWithPath: old).appendingPathComponent(
                                name
                            )
                        )
                    }
                    try FileManager.default.createSymbolicLink(
                        at: fallback.appendingPathComponent("wendy"),
                        withDestinationURL: URL(fileURLWithPath: executable)
                    )
                    let legacy = try await session(
                        root.appendingPathComponent("ssh-old"),
                        remote: true,
                        tools: fallback.path
                    )
                    try await seed(legacy)
                    try await legacy.sh(
                        LocalCLIAssertions.quote(old + "/swift-e2e-testing")
                            + " _observe-connections --help"
                    ) { result in
                        #expect(result.status.isSuccess)
                        #expect(
                            !result.stdout.contains(WendyConnectionObservationOutcome.capability)
                        )
                    }
                    #expect(try await !legacy.supportsProvisionedConnectionObservation())
                    let refusal = try await LocalCLIAssertions.run(
                        legacy,
                        ["none", "127.0.0.1:1"],
                        exit: 17,
                        monitorNetwork: true
                    )
                    #expect(
                        refusal.stdout == "sample stdout 🐧\n" && refusal.stderr == "sample stderr\n"
                    )
                    var explicitEnv = legacy.env
                    explicitEnv["WENDY_E2E_OBSERVER_TOOLS_DIR"] = fallback.path
                    let explicit = try await WendyE2ESession.begin(
                        for: legacy.machine,
                        workingDirectory: legacy.workingDirectory,
                        env: explicitEnv
                    )
                    await #expect(throws: WendyConnectionObservationFailure.unavailable) {
                        try await explicit.supportsProvisionedConnectionObservation()
                    }
                    try await probe(control, executable: executable, endpoint: endpoint)
                    print(
                        "{\"oldPairFallback\":true,\"explicitOldPairRejected\":true,\"peerSurvived\":true}"
                    )
                }
                let bare = root.appendingPathComponent("bare cli bin")
                try FileManager.default.createDirectory(
                    at: bare,
                    withIntermediateDirectories: false
                )
                try FileManager.default.createSymbolicLink(
                    at: bare.appendingPathComponent("wendy"),
                    withDestinationURL: URL(fileURLWithPath: executable)
                )
                let unprovisioned = try await session(
                    root.appendingPathComponent("ssh-bare"),
                    remote: true,
                    tools: bare.path
                )
                try await seed(unprovisioned)
                #expect(try await !unprovisioned.supportsProvisionedConnectionObservation())
                _ = try await LocalCLIAssertions.run(
                    unprovisioned,
                    ["none", "127.0.0.1:1"],
                    exit: 17,
                    monitorNetwork: true
                )
                let broken = root.appendingPathComponent("broken native pair")
                try FileManager.default.createDirectory(
                    at: broken,
                    withIntermediateDirectories: false
                )
                try FileManager.default.createSymbolicLink(
                    at: broken.appendingPathComponent("swift-e2e-testing"),
                    withDestinationURL: tools.appendingPathComponent("swift-e2e-testing")
                )
                try FileManager.default.createSymbolicLink(
                    at: broken.appendingPathComponent("wendy-e2e-process"),
                    withDestinationURL: URL(fileURLWithPath: "/usr/bin/false")
                )
                let failed = try await session(
                    root.appendingPathComponent("ssh-broken"),
                    remote: true,
                    tools: broken.path
                )
                await #expect(
                    throws: WendyConnectionObservationFailure.transport(
                        code: 79,
                        signal: 0,
                        timedOut: false
                    )
                ) {
                    try await failed.supportsProvisionedConnectionObservation()
                }
                for (index, mode) in [
                    "primary-single", "primary", "both", "secondary", "exit-one", "signal",
                    "missing", "partial-timeout",
                ].enumerated() {
                    let saved = mode != "primary-single"
                    let childMode = saved ? mode : "primary"
                    let cli = try await session(
                        root.appendingPathComponent("ssh-\(index)"),
                        remote: true,
                        tools: tools.path,
                        coverage: "coverage-\(index)"
                    )
                    try await seed(cli)
                    #expect(!cli.supportsConnectionObservation)
                    #expect(try await cli.supportsProvisionedConnectionObservation())
                    if mode == "missing" {
                        await #expect(throws: WendyConnectionObservationFailure.missingExecutable) {
                            try await cli.runObservingConnections(
                                executable: root.path + "/absent",
                                arguments: [],
                                savedDefault: true
                            )
                        }
                    } else {
                        let result = try await cli.runObservingConnections(
                            executable: executable,
                            arguments: [childMode, "127.0.0.1:1"],
                            savedDefault: saved
                        )
                        #expect(result.machine == cli.machine)
                        #expect(
                            try await LocalCLIAssertions.read(cli, path: "child-pid")
                                == result.processID
                        )
                        #expect(result.timedOut == (mode == "partial-timeout"))
                        if mode == "signal" {
                            #expect(result.status.terminationSignal == SIGTERM)
                            #expect(
                                try await LocalCLIAssertions.read(cli, path: "cli-exit") == "241"
                            )
                        } else if mode == "partial-timeout" {
                            #expect(
                                result.stdout == "partial stdout\n"
                                    && result.stderr.contains("partial stderr\n")
                            )
                        } else {
                            #expect(result.status.exitCode == (mode == "exit-one" ? 1 : 17))
                            #expect(
                                result.stdout == "sample stdout 🐧\n"
                                    && result.stderr == "sample stderr\n"
                            )
                            let details = try #require(
                                JSONSerialization.jsonObject(
                                    with: Data(
                                        try await LocalCLIAssertions.read(
                                            cli,
                                            path: "child-details.json"
                                        ).utf8
                                    )
                                ) as? [String: Any]
                            )
                            let env = try #require(details["environment"] as? [String: String])
                            #expect(details["stdinEOF"] as? Bool == true)
                            #expect(
                                env["GOCOVERDIR"] == cli.env["GOCOVERDIR"]
                                    && env["UNRELATED_SECRET"] == nil
                                    && env["WENDY_AGENT_SOCKET"] == nil
                            )
                            #expect(
                                env["HOME"] == cli.env["HOME"] && env["PATH"] == cli.env["PATH"]
                                    && env["TMPDIR"] == cli.env["TMPDIR"]
                            )
                            let cwd = try #require(details["cwd"] as? String)
                            #expect(
                                URL(fileURLWithPath: cwd).resolvingSymlinksInPath()
                                    == URL(fileURLWithPath: cli.workingDirectory!)
                                    .resolvingSymlinksInPath()
                            )
                        }
                    }
                    var expected = [
                        "positiveControl": 1,
                        "connections": ["primary", "both"].contains(childMode) ? 1 : 0,
                    ]
                    if saved {
                        expected.merge(
                            [
                                "defaultPositiveControl": 1,
                                "defaultConnections": ["both", "secondary"].contains(mode) ? 1 : 0,
                            ],
                            uniquingKeysWith: { _, new in new }
                        )
                    }
                    #expect(try await counts(cli) == expected)
                    if mode != "missing" {
                        try await cli.sh(
                            "if kill -0 \"$(cat child-pid)\" 2>/dev/null; then exit 1; fi"
                        )
                    }
                    try await cli.sh("cmp \"$HOME/.wendy/config.json\" before-config/config.json")
                    try await probe(control, executable: executable, endpoint: endpoint)
                    #expect(kill(peerPID, 0) == 0)
                    print("{\"sshObserver\":\"\(mode)\",\"peerSurvived\":true}")
                }
                let rejected = try await session(
                    root.appendingPathComponent("ssh-divergent"),
                    remote: true,
                    tools: tools.path
                )
                try await seed(rejected)
                try await rejected.sh("printf '{}' > before-config/config.json")
                await #expect(throws: WendyConnectionObservationFailure.setup) {
                    try await rejected.runObservingConnections(
                        executable: executable,
                        arguments: ["both", "127.0.0.1:1"],
                        savedDefault: true
                    )
                }
                try await rejected.sh(
                    "test ! -e child-pid && test ! -e cli-exit && test ! -e network-observation.json"
                )
                try await probe(control, executable: executable, endpoint: endpoint)
                try await sidecar.closeStdin()
                #expect(try await sidecar.wait(deadline: .now.advanced(by: .seconds(3))).isSuccess)
                #expect(kill(peerPID, 0) == -1 && errno == ESRCH)
            } catch {
                try await sidecar.cleanup()
                throw error
            }
        }
    }
#endif
