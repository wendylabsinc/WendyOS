import Foundation
import Testing
import WendyE2ETesting

private let authModesReadinessFixtureEnabled: Bool = {
    #if os(Linux)
        ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_READINESS_FIXTURE"] != nil
            && WendyE2EMachine.cli.isLocal && WendyE2EMachine.agent.isLocal
    #else
        false
    #endif
}()

@Suite(
    .serialized,
    .enabled(
        if: authModesReadinessFixtureEnabled,
        "Requires an explicitly supplied private empty target-store fixture on local Linux"
    )
)
struct AuthModesReadinessTests {
    /** Read-only app inventory across normal keyless changes. The externally
     owned store stays empty: no image build, workload, Docker or host runtime.
     This qualifies the live caller's exact native entry without using a board. */
    @Test(.timeLimit(.minutes(3)))
    func `A18 A19 native read readiness preserves the selected caller environment`() async throws {
        #if os(Linux)
            try #require(
                ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_DISPOSABLE_AGENT"]
                    == "true"
            )
            struct Fixture: Decodable, Sendable {
                let disposable: Bool
                let containerdAddress: String
                let ctrBinary: String
            }
            let path = try #require(
                ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_READINESS_FIXTURE"]
            )
            let fixture = try JSONDecoder().decode(
                Fixture.self,
                from: Data(contentsOf: URL(fileURLWithPath: path))
            )
            try #require(
                fixture.disposable
                    && !["/run/containerd/containerd.sock", "/var/run/containerd/containerd.sock"]
                        .contains(fixture.containerdAddress)
            )
            let attributes = try FileManager.default.attributesOfItem(
                atPath: fixture.containerdAddress
            )
            try #require(attributes[.type] as? FileAttributeType == .typeSocket)
            try #require(FileManager.default.isExecutableFile(atPath: fixture.ctrBinary))
            let artifacts = URL(
                fileURLWithPath: try WendyE2ERecorder(
                    filePath: #filePath,
                    function: #function,
                    line: #line
                ).testDirectoryPath
            )
            try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
                @Sendable func emptyStore() async throws {
                    for kind in ["images", "containers", "tasks"] {
                        let result = try await cli.run(
                            executable: fixture.ctrBinary,
                            arguments: [
                                "--address", fixture.containerdAddress, "--namespace", "default",
                                kind, "list", "--quiet",
                            ],
                            timeoutSeconds: 20,
                            recording: .privateCommand
                        )
                        try AuthModesDirectCLI.requirePublic(
                            Data(result.stdout.utf8),
                            Data(result.stderr.utf8)
                        )
                        try result.requireSuccess()
                        #expect(!result.timedOut && result.stdout.isEmpty && result.stderr.isEmpty)
                    }
                }
                try await emptyStore()
                let agent = try AuthModesOwnedAgent(
                    cli: cli,
                    artifacts: artifacts,
                    containerdAddress: fixture.containerdAddress
                )
                try await agent.withCleanup { agent in
                    let owner = try await AuthModesComputer.create(
                        cli: cli,
                        root: agent.root,
                        name: "readiness-owner",
                        address: agent.address
                    )
                    let stranger = try await AuthModesComputer.create(
                        cli: cli,
                        root: agent.root,
                        name: "readiness-stranger",
                        address: agent.address
                    )
                    let beforeIdentity = try Data(
                        contentsOf: URL(fileURLWithPath: stranger.identity.path)
                    )
                    // Exercise the same entry as the booked-board suite against
                    // this test-owned Agent. No external target is loaded or used.
                    let live = AuthModesLiveFixture(
                        device: agent.address,
                        resource: "test-owned-agent",
                        holder: "explicitly disposable guest",
                        recoveryDirectory: agent.root.path,
                        cloudGRPC: nil,
                        tenant: nil,
                        mdnsInstance: nil,
                        disposableEnrollment: false
                    )
                    try #require(live.config(stranger.name) == stranger.directory.path)
                    try await agent.start()
                    _ = try await owner.success(["device", "access", "close", "--yes"])
                    try await agent.restartAfterMutation()
                    let trusted = try await owner.keys()
                    for enabled in [true, false] {
                        _ = try await owner.success([
                            "device", "access", "keyless", enabled ? "on" : "off",
                        ])
                        try await agent.restartAfterMutation()
                        try await owner.access(shape: "closed", role: "owner", keyless: enabled)
                        try await live.waitForApps(
                            cli,
                            role: stranger.name,
                            allowed: enabled
                        ) {
                            try await agent.requireRunning()
                        }
                        if enabled {
                            let inventory = try await stranger.success(
                                ["device", "apps", "list"],
                                connectionNotice: true
                            )
                            let empty = try AuthModesJSON.object(inventory.stdout) as? [Any]
                            #expect(empty?.isEmpty == true)
                        } else {
                            _ = try await stranger.refused(
                                ["device", "apps", "list"],
                                diagnostic: "does not trust this computer's key"
                            )
                        }
                        #expect(try await owner.keys() == trusted)
                        try AuthModesDirectCLI.requireUnchanged(
                            beforeIdentity,
                            at: stranger.identity.path
                        )
                        try await emptyStore()
                    }
                }
                try await emptyStore()
            }
        #endif
    }
}
