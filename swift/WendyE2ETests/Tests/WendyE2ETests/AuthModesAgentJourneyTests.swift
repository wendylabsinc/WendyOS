import Foundation
import Testing
import WendyE2ETesting

private let authModesAgentJourneySupported: Bool = {
    #if os(Linux)
        return WendyE2EMachine.cli.isLocal && WendyE2EMachine.agent.isLocal
            && (ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_DISPOSABLE_AGENT"]
                == "true"
                || ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_REGISTRY"] == "true"
                || ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_SEED"] == "true"
                || ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_INTERACTIVE"] == "true"
                || ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_SUDO_FIXTURE"] != nil
                || ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_LEGACY_FIXTURE"] != nil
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
            if: ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_LEGACY_FIXTURE"] != nil
        )
    )
    func `A20 legacy Agent info remains usable while access shape commands explain compatibility`()
        async throws
    {
        try await runJourney(
            arguments: ["--legacy-fixture"],
            fixtureEnvironment: "WENDY_E2E_AUTH_MODES_LEGACY_FIXTURE",
            expected: "Legacy Agent read-only info succeeds",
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
    @Test(.enabled(if: ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_SEED"] == "true"))
    func `A30 consumes the owner seed and persists ordinary ownership across cold starts`()
        async throws
    {
        try await runJourney(
            arguments: ["--seed"],
            expected: "A30 consumed the install seed once",
            filePath: #filePath,
            function: #function,
            line: #line
        )
    }

    /**
     Builds a tiny local image, then uses the normal CLI's authenticated registry
     path to deploy and update a stopped app. Exact inventory/version assertions
     and independent exported image markers precede owned app removal and Open
     restoration. A fresh keyless computer deploys a separate stopped app while
     preserving the control image and trusted keys; switching off refuses it.
     The private Docker builder and target store are externally
     provisioned; pre-existing image refs are preserved. The separately opted-in
     app lifecycle adds ordinary operator start/stop/restart with independent HTTP
     payload, process-instance and backend-task assertions; viewer refusals preserve it.
     Operator app attach reads only its marker. A third image uses normal forced
     chunked delivery and a marker-only one-shot, with independent image proof.
     */
    @Test(
        .enabled(if: ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_REGISTRY"] == "true")
    )
    func `deploys and updates an ordinary image through the authenticated registry`() async throws {
        try await runJourney(
            arguments: ["--registry-fixture"],
            fixtureEnvironment: "WENDY_E2E_AUTH_MODES_REGISTRY_FIXTURE",
            expected: "Production CLI registry deploy/update and exact app removal verified",
            filePath: #filePath,
            function: #function,
            line: #line
        )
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
                    let known =
                        result.status.isSuccess && result.stderr.isEmpty
                        && result.stdout.split(separator: "\n").contains(
                            "AUTH_MODES_WARM_DISCOVERY_LOST_CLOSED"
                        )
                    if known
                        && ProcessInfo.processInfo.environment[
                            "WENDY_E2E_AUTH_MODES_STRICT_DISCOVERY"
                        ] != "true"
                    {
                        withKnownIssue(
                            "WDY-4450: repeated LAN discovery drops the Closed marker for a trusted device"
                        ) {
                            #expect(result.stdout.contains("WARM_DISCOVERY_CLOSED_CONTRACT_PASSED"))
                        }
                    } else {
                        #expect(result.stdout.contains("WARM_DISCOVERY_CLOSED_CONTRACT_PASSED"))
                    }
                }
            }
        }
    }
}
