import Foundation
import Testing
import WendyE2ETesting

private let authModesOwnedLegacyEnabled: Bool = {
    #if os(Linux)
        ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_LEGACY_FIXTURE"] != nil
            && WendyE2EMachine.cli.isLocal && WendyE2EMachine.agent.isLocal
    #else
        false
    #endif
}()

@Suite(
    .serialized,
    .enabled(
        if: authModesOwnedLegacyEnabled,
        "Requires the separately identified legacy binary on a disposable Linux guest"
    )
)
struct AuthModesLegacyTests {
    /** The old Agent is a distinct, uninstrumented read-only compatibility
     fixture. Normal current managed-Agent intervals, when enabled, are separate. */
    @Test(.timeLimit(.minutes(3)))
    func `A20 owned legacy Agent gives info and actionable unsupported shape guidance`()
        async throws
    {
        #if os(Linux)
            try #require(
                ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_DISPOSABLE_AGENT"]
                    == "true",
                "Opted-in legacy compatibility requires an explicitly disposable guest"
            )
            struct Fixture: Decodable {
                let disposable: Bool
                let binary: String
                let sha256: String
            }
            let path = try #require(
                ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_LEGACY_FIXTURE"]
            )
            let fixture = try JSONDecoder().decode(
                Fixture.self,
                from: Data(contentsOf: URL(fileURLWithPath: path))
            )
            try #require(
                fixture.disposable && fixture.sha256.count == 64
                    && fixture.sha256.allSatisfy(\.isHexDigit)
            )
            let artifacts = URL(
                fileURLWithPath: try WendyE2ERecorder(
                    filePath: #filePath,
                    function: #function,
                    line: #line
                ).testDirectoryPath
            )
            try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
                let current =
                    (WendyE2EEnvironment.agentBinDirectory ?? WendyE2EEnvironment.cliBinDirectory
                        ?? AuthModesFixture.root + "/go/bin") + "/wendy-agent"
                let hashed = try await cli.run(
                    executable: "/usr/bin/sha256sum",
                    arguments: [current],
                    timeoutSeconds: 20,
                    recording: .privateCommand
                )
                try AuthModesDirectCLI.requirePublic(
                    Data(hashed.stdout.utf8),
                    Data(hashed.stderr.utf8)
                )
                try hashed.requireSuccess()
                let currentHash = try #require(
                    hashed.stdout.split(whereSeparator: \.isWhitespace).first
                )
                try #require(
                    currentHash != fixture.sha256,
                    "Legacy and current Agent binaries must be distinct"
                )
                let agent = try AuthModesOwnedAgent(
                    cli: cli,
                    artifacts: artifacts,
                    binary: URL(fileURLWithPath: fixture.binary),
                    legacy: true
                )
                try await agent.withCleanup { agent in
                    let reader = try await AuthModesComputer.create(
                        cli: cli,
                        root: agent.root,
                        name: "legacy-reader",
                        address: agent.address
                    )
                    let before = try Data(contentsOf: URL(fileURLWithPath: reader.identity.path))
                    try await agent.start(expectedHash: fixture.sha256)
                    let result = try await reader.success(
                        ["device", "info"],
                        connectionNotice: true
                    )
                    struct Info: Decodable {
                        let version: String
                        let os: String
                    }
                    let info = try JSONDecoder().decode(Info.self, from: result.stdoutBytes)
                    #expect(!info.version.isEmpty && !info.os.isEmpty)
                    for command in [["device", "access"], ["device", "keys", "list"]] {
                        _ = try await reader.refused(
                            command,
                            diagnostic:
                                "this device's agent does not support access shapes; update it with 'wendy device update'"
                        )
                    }
                    try AuthModesDirectCLI.requireUnchanged(before, at: reader.identity.path)
                }
            }
        #endif
    }
}
