import Foundation
import Testing
import WendyE2ETesting

private let authModesAgentJourneySupported: Bool = {
    #if os(Linux)
        return WendyE2EMachine.cli.isLocal && WendyE2EMachine.agent.isLocal
            && (ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_DISPOSABLE_AGENT"]
                == "true"
                || ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_REGISTRY"] == "true")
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
    /**
     Builds a tiny local image, then uses the normal CLI's authenticated registry
     path to deploy and update a stopped app. Exact inventory/version assertions
     and independent exported image markers precede owned app removal and Open
     restoration. A fresh keyless computer deploys a separate stopped app while
     preserving the control image and trusted keys; switching off refuses it.
     The private Docker builder and target store are externally
     provisioned; pre-existing image refs are preserved. No app is started.
     */
    @Test(
        .enabled(if: ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_REGISTRY"] == "true")
    )
    func `deploys and updates an ordinary image through the authenticated registry`() async throws {
        let fixture = try #require(
            ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_REGISTRY_FIXTURE"]
        )
        let directory = try #require(
            ProcessInfo.processInfo.environment["WENDY_E2E_AGENT_BIN_DIR"]
        )
        try #require(WendyE2EEnvironment.isolation != .none)
        try #require(FileManager.default.isExecutableFile(atPath: directory + "/wendy-agent"))
        let artifacts = try WendyE2ERecorder(
            filePath: #filePath,
            function: #function,
            line: #line
        ).testDirectoryPath
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            let script = AuthModesFixture.root + "/.github/ci-tests/auth-modes/agent_journey.py"
            try await cli.sh(
                "python3 \(AuthModesFixture.quote(script)) --agent \(AuthModesFixture.quote(directory + "/wendy-agent")) --registry-fixture \(AuthModesFixture.quote(fixture)) --artifacts \(AuthModesFixture.quote(artifacts)) --cli \"$(command -v wendy)\""
            ) { result in
                #expect(result.status.isSuccess)
                #expect(result.stderr.isEmpty)
                #expect(
                    result.stdout.contains(
                        "Production CLI registry deploy/update and exact app removal verified"
                    )
                )
            }
        }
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
        try #require(WendyE2EEnvironment.isolation != .none)
        let directory = try #require(
            ProcessInfo.processInfo.environment["WENDY_E2E_AGENT_BIN_DIR"]
        )
        try #require(
            FileManager.default.isExecutableFile(atPath: directory + "/wendy-agent"),
            "Requested production Agent binary is missing or nonexecutable"
        )
        let artifacts = try WendyE2ERecorder(
            filePath: #filePath,
            function: #function,
            line: #line
        ).testDirectoryPath
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            let script = AuthModesFixture.root + "/.github/ci-tests/auth-modes/agent_journey.py"
            try await cli.sh(
                "python3 \(AuthModesFixture.quote(script)) --agent \(AuthModesFixture.quote(directory + "/wendy-agent")) --artifacts \(AuthModesFixture.quote(artifacts)) --cli \"$(command -v wendy)\""
            ) { result in
                #expect(result.status.isSuccess)
                #expect(result.stderr.isEmpty)
                #expect(result.stdout.contains("Open restoration"))
            }
        }
    }
}
