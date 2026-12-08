import Foundation
import Testing
import WendyE2ETesting

private let authModesLANBoundaryEnabled: Bool = {
    #if os(Linux)
        return WendyE2EMachine.cli.isLocal && WendyE2EMachine.agent.isLocal
            && ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_LAN_FIXTURE"] != nil
            && ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_DISPOSABLE_AGENT"]
                == "true"
    #else
        return false
    #endif
}()

/// Consumer/cleanup boundary proof only. No DNS-SD publication or A20 discovery
/// acceptance is inferred from this control; the historical caller remains.
struct AuthModesLANBoundaryControls {
    @Test(.enabled(if: authModesLANBoundaryEnabled, "Requires the provisioned local Linux scopes"))
    func `LAN fixture scope identity and exact template cleanup can repeat`() async throws {
        #if os(Linux)
            let artifacts = URL(
                fileURLWithPath: try WendyE2ERecorder(
                    filePath: #filePath,
                    function: #function,
                    line: #line
                ).testDirectoryPath
            )
            try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
                let root = try AuthModesInstallerFixture.privateRoot()
                defer { AuthModesInstallerFixture.remove(root) }
                for iteration in 0..<2 {
                    let fixture = try AuthModesLANFixture(artifacts: artifacts)
                    var failure: (any Error)?
                    do {
                        try await fixture.verifyClient(cli)
                        let client = try await AuthModesComputer.create(
                            cli: cli,
                            root: root,
                            name: "client-\(iteration)",
                            address: "unused",
                            prefix: fixture.scope.clientPrefix
                        )
                        let observed = try await AuthModesDirectCLI.identity(
                            cli,
                            configDirectory: client.directory,
                            prefix: fixture.scope.clientPrefix
                        )
                        try #require(observed.fingerprint == client.identity.fingerprint)
                        let completePublicIdentity = observed.fullJSON == client.identity.fullJSON
                        try #require(completePublicIdentity)
                        let human = try await client.success(
                            ["auth", "local-key", "show"],
                            json: false
                        )
                        let expectedExport = try Data(contentsOf: client.publicExport)
                        let exactExport = human.stdoutBytes == expectedExport
                        try #require(exactExport)
                        for path in ["/var/lib/wendy/agent-control", "/var/lib/wendy/sensor-read"] {
                            try FileManager.default.createDirectory(
                                atPath: path,
                                withIntermediateDirectories: false,
                                attributes: [.posixPermissions: 0o700]
                            )
                        }
                    } catch { failure = error }
                    do { try fixture.cleanup(pids: []) } catch {
                        if failure == nil {
                            failure = error
                        } else {
                            Issue.record(error, "LAN fixture boundary cleanup also failed")
                        }
                    }
                    if let failure { throw failure }
                }
                print(
                    "Two actual ordinary-user client identities and exact template/empty-directory cleanup iterations; no discovery or Agent proof"
                )
            }
        #endif
    }
}
