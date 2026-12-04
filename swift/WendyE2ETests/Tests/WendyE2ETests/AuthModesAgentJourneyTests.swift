import Foundation
import Testing
import WendyE2ETesting

private let authModesAgentJourneySupported: Bool = {
    #if os(Linux)
        return WendyE2EMachine.cli.isLocal && WendyE2EMachine.agent.isLocal
            && (ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_DISPOSABLE_AGENT"]
                == "true"
                || ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_SEED"] == "true"
                || ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_INTERACTIVE"] == "true"
                || ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_SUDO_FIXTURE"] != nil
                || ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_NAMESPACE_FIXTURE"]
                    != nil)
    #else
        return false
    #endif
}()

@Suite(
    .serialized,
    .enabled(
        if: authModesAgentJourneySupported,
        "Opt-in production Agent lifecycle on a disposable Linux guest"
    )
)
struct `'Auth Modes production Agent journey'` {
    @Test(
        .enabled(
            if: ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_SUDO_FIXTURE"] != nil
        )
    )
    func `A01 true sudo preserves the invoking users identity and refuses root creation`()
        async throws
    {
        try await runJourney(
            arguments: ["--sudo-fixture"],
            fixtureEnvironment: "WENDY_E2E_AUTH_MODES_SUDO_FIXTURE",
            expected: "A01 true sudo refused creation and preserved",
            filePath: #filePath,
            function: #function,
            line: #line
        )
    }

    @Test(
        .enabled(
            if: ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_INTERACTIVE"] == "true"
        )
    )
    func `A04 A28 desktop picker previews and explicit owner consent remain non flashing`()
        async throws
    {
        try await runJourney(
            arguments: ["--interactive"],
            expected: "Interactive desktop previews/refusals and explicit owner consent verified",
            filePath: #filePath,
            function: #function,
            line: #line
        )
    }

    @Test(
        .enabled(
            if: ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_NAMESPACE_FIXTURE"] != nil
        )
    )
    func `A25 offline Enrolled startup retains dormant keys across six Cloud managed refusals`()
        async throws
    {
        try await runJourney(
            arguments: ["--offline-enrolled", "--namespace-fixture"],
            fixtureEnvironment: "WENDY_E2E_AUTH_MODES_NAMESPACE_FIXTURE",
            expected: "Offline Enrolled startup and six Cloud-managed refusals",
            filePath: #filePath,
            function: #function,
            line: #line
        )
    }

    @Test(
        .enabled(
            if: ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_NAMESPACE_FIXTURE"] != nil
        )
    )
    func `A20 observes private LAN discovery local socket status and the real remote contact PID`()
        async throws
    {
        try await runJourney(
            arguments: ["--namespace-fixture"],
            fixtureEnvironment: "WENDY_E2E_AUTH_MODES_NAMESPACE_FIXTURE",
            expected:
                "Private LAN discovery, local socket operator status and authenticated viewer contact verified",
            checksWarmDiscovery: true,
            filePath: #filePath,
            function: #function,
            line: #line
        )
    }

    @Test(
        .enabled(
            if: ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_DISPOSABLE_AGENT"]
                == "true"
        )
    )
    func `A29 recovers the same owners from its own backup after offline truncation`() async throws
    {
        try await runJourney(
            arguments: ["--recover-store"],
            expected: "A29 restored its own valid backup",
            filePath: #filePath,
            function: #function,
            line: #line
        )
    }

    /// A30 config-partition consumption and persistence on a disposable Linux guest.
    /// This does not install an image or exercise any assisted USB first-boot route.
    @Test(
        .timeLimit(.minutes(5)),
        .enabled(if: ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_SEED"] == "true")
    )
    func `A30 consumes the owner seed and persists ordinary ownership across cold starts`()
        async throws
    {
        #if os(Linux)
            try #require(WendyE2EEnvironment.isolation != .none)
            let requestedDirectory = ProcessInfo.processInfo.environment["WENDY_E2E_AGENT_BIN_DIR"]
            let directory = try #require(requestedDirectory)
            let binary = URL(fileURLWithPath: directory + "/wendy-agent")
            try #require(
                FileManager.default.isExecutableFile(atPath: binary.path),
                "Requested production Agent binary is missing or nonexecutable"
            )
            let artifacts = URL(
                fileURLWithPath: try WendyE2ERecorder(
                    filePath: #filePath,
                    function: #function,
                    line: #line
                ).testDirectoryPath
            )
            try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
                let seedFixture = try AuthModesSeedFixture(artifacts: artifacts)
                let agent = try AuthModesOwnedAgent(
                    cli: cli,
                    artifacts: artifacts,
                    binary: binary
                )
                var failure: (any Error)?
                do {
                    try await agent.withCleanup { agent in
                        let owner = try await AuthModesComputer.create(
                            cli: cli,
                            root: agent.root,
                            name: "seed-owner",
                            address: agent.address
                        )
                        let operatorKey = try await AuthModesComputer.create(
                            cli: cli,
                            root: agent.root,
                            name: "seed-operator",
                            address: agent.address
                        )
                        let row: [String: Any] = [
                            "public_key": owner.identity.publicKey, "role": "owner",
                            "label": "A30 installer",
                            "added_at": ISO8601DateFormatter().string(from: Date()),
                            "added_by": "install",
                        ]
                        let object: [String: Any] = [
                            "shape": "closed", "keyless_apps": false, "keys": [row],
                        ]
                        let seed = try JSONSerialization.data(
                            withJSONObject: object,
                            options: [.sortedKeys]
                        )
                        try AuthModesDirectCLI.requirePublic(seed, Data())
                        try seed.write(
                            to: artifacts.appendingPathComponent("auth-modes-public-seed.json")
                        )
                        let state = agent.config.appendingPathComponent("trusted-keys.json")
                        let applied = agent.config.appendingPathComponent(
                            "trusted-keys.seed-applied"
                        )
                        var unknown = object
                        unknown["future"] = 1
                        let badSeeds: [(String, Data)] = [
                            ("truncated", Data(seed.prefix(seed.count / 2))),
                            ("BOM", Data([0xef, 0xbb, 0xbf]) + seed),
                            ("unknown field", try JSONSerialization.data(withJSONObject: unknown)),
                        ]
                        for (name, data) in badSeeds {
                            try await seedFixture.write(data)
                            try await agent.start()
                            let refusal = try await owner.refused(
                                ["device", "apps", "list"],
                                diagnostic: "does not trust this computer's key"
                            )
                            let exit = try #require(refusal.result.status.exitCode)
                            try #require(exit != 0)
                            try #require(refusal.stdoutBytes.isEmpty)
                            try await agent.requireUnusableStoreDiagnostic("seed")
                            let retained = try Data(contentsOf: seedFixture.source) == data
                            try #require(retained)
                            try #require(!FileManager.default.fileExists(atPath: state.path))
                            try #require(!FileManager.default.fileExists(atPath: applied.path))
                            print("A30 unusable seed retained protectively Closed: " + name)
                            try await agent.finish()
                        }
                        try await seedFixture.write(seed)
                        let expectedHash = try await seedFixture.hashSource(cli)
                        try await agent.start()
                        try await owner.access(shape: "closed", role: "owner", display: true)
                        let copiedExactly = try Data(contentsOf: state) == seed
                        try #require(copiedExactly)
                        for file in [state, applied] {
                            let mode =
                                try FileManager.default.attributesOfItem(atPath: file.path)[
                                    .posixPermissions
                                ] as? NSNumber
                            try #require(mode?.intValue == 0o600)
                        }
                        let actualHash = try String(contentsOf: applied, encoding: .utf8)
                        try #require(actualHash == expectedHash)
                        try #require(
                            !FileManager.default.fileExists(atPath: seedFixture.source.path)
                        )
                        let keys = try await owner.keys()
                        try #require(keys.count == 1)
                        try #require(keys[0].fingerprint == owner.identity.fingerprint)
                        try #require(keys[0].role == "owner")
                        try #require(keys[0].label == "A30 installer")
                        try #require(keys[0].addedBy == "install")
                        try #require(keys[0].thisComputer == true)
                        try await agent.finish()
                        try await agent.start()
                        try await owner.access(shape: "closed", role: "owner")
                        let coldEqual = try Data(contentsOf: state) == seed
                        try #require(coldEqual)
                        try #require(
                            !FileManager.default.fileExists(atPath: seedFixture.source.path)
                        )
                        _ = try await owner.success([
                            "device", "keys", "add", operatorKey.publicExport.path,
                            "--role", "operator", "--label", "A30 operator",
                        ])
                        let persisted = try Data(contentsOf: state)
                        let inventory = try await owner.success(["device", "keys", "list"])
                        try await agent.finish()
                        var pendingRow = row
                        pendingRow["label"] = "A30 pending install"
                        var pendingObject = object
                        pendingObject["keys"] = [pendingRow]
                        let pending = try JSONSerialization.data(
                            withJSONObject: pendingObject,
                            options: [.sortedKeys]
                        )
                        try await seedFixture.write(pending)
                        try await agent.start()
                        try await operatorKey.access(
                            shape: "closed",
                            role: "operator",
                            display: true
                        )
                        try await owner.access(shape: "closed", role: "owner")
                        let pendingPreservedState = try Data(contentsOf: state) == persisted
                        try #require(pendingPreservedState)
                        let after = try await owner.success(["device", "keys", "list"])
                        let pendingPreservedInventory = after.stdoutBytes == inventory.stdoutBytes
                        try #require(pendingPreservedInventory)
                        try #require(
                            !FileManager.default.fileExists(atPath: seedFixture.source.path)
                        )
                        let retainedHash = try String(contentsOf: applied, encoding: .utf8)
                        try #require(retainedHash == expectedHash)
                        let receipt: [String: Any] = [
                            "scope":
                                "Closed seed consumption in private /config tmpfs; no USB or reopen",
                            "seedSHA256": expectedHash,
                            "ownerFingerprint": owner.identity.fingerprint,
                            "badSeedsRetained": ["truncated", "BOM", "unknown field"],
                            "stateBytesEqualSeed": true, "stateMode": 0o600, "receiptMode": 0o600,
                            "sourceConsumed": true, "coldPersistence": true,
                            "pendingSeedPreservedRoleChanges": true,
                        ]
                        try JSONSerialization.data(withJSONObject: receipt, options: [.sortedKeys])
                            .write(
                                to: artifacts.appendingPathComponent("auth-modes-seed-result.json")
                            )
                        print(
                            "A30 Closed seed consumed once; exact bytes/hash/modes and cold owner/operator persistence verified"
                        )
                    }
                } catch { failure = error }
                // Always attempt exact-content seed cleanup, even if reap failed.
                do { try await seedFixture.cleanup() } catch {
                    if failure == nil {
                        failure = error
                    } else {
                        Issue.record(error, "Seed cleanup also failed")
                    }
                }
                if let failure { throw failure }
            }
        #endif
    }

    /**
     The closing computer manages four real local identities across production
     Agent restarts. Owner-only refusals preserve the trusted list, keyless
     changes preserve every role, and reopening restores Open without old keys.

     A disposable Agent uses the runner's binary and private directories/ports.
     Its per-process native counters are checked separately from the runner's
     managed Agent, whose coverage reset/export PID remains unchanged. This
     proves an isolated Linux journey, not physical installation or Cloud.
     */
    @Test(
        .enabled(
            if: ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_DISPOSABLE_AGENT"]
                == "true"
        )
    )
    func `restores Open after trusted roles and actual keyless restarts`() async throws {
        try await runJourney(
            arguments: [],
            expected: "Open restoration",
            filePath: #filePath,
            function: #function,
            line: #line
        )
    }

    private func runJourney(
        arguments: [String],
        fixtureEnvironment: String? = nil,
        expected: String,
        checksWarmDiscovery: Bool = false,
        filePath: String,
        function: String,
        line: Int
    ) async throws {
        try #require(WendyE2EEnvironment.isolation != .none)
        let directory = try #require(ProcessInfo.processInfo.environment["WENDY_E2E_AGENT_BIN_DIR"])
        try #require(
            FileManager.default.isExecutableFile(atPath: directory + "/wendy-agent"),
            "Requested production Agent binary is missing or nonexecutable"
        )
        var parameters = arguments
        if let fixtureEnvironment {
            parameters.append(try #require(ProcessInfo.processInfo.environment[fixtureEnvironment]))
        }
        let artifacts = try WendyE2ERecorder(filePath: filePath, function: function, line: line)
            .testDirectoryPath
        let script = AuthModesFixture.root + "/.github/ci-tests/auth-modes/agent_journey.py"
        parameters += ["--agent", directory + "/wendy-agent", "--artifacts", artifacts]
        let command =
            (["python3", script] + parameters).map(AuthModesFixture.quote).joined(separator: " ")
            + " --cli \"$(command -v wendy)\""
        try await CLIAndAgentScenario().run(
            authenticated: false,
            filePath: filePath,
            function: function,
            line: line
        ) { cli, _ in
            try await cli.sh(command) { result in
                #expect(result.status.isSuccess)
                #expect(result.stderr.isEmpty)
                #expect(result.stdout.contains(expected))
                if checksWarmDiscovery {
                    try AuthModesKnownIssues.warmDiscovery(
                        commandSucceeded: result.status.isSuccess,
                        stdout: result.stdout,
                        stderr: result.stderr
                    )
                }
            }
        }
    }
}
