import Foundation
import Testing
import WendyE2ETesting

@Suite
struct `'wendy vm'` {
    /**
     A developer creates a generic ARM64 simulator from the released WendyOS image.
     The stopped inventory identifies the release. Creating the same name again
     preserves the original disk. A background start exposes the named guest's
     Agent and running address. Starting twice keeps the same emulator, and
     removal while running refuses. After graceful shutdown, the same disk
     and network identity boot again with a cleanly closed data journal. Final removal preserves the image cache
     and unrelated files in the VM store.
     */
    @Test(.enabled(if: ProcessInfo.processInfo.environment["WENDY_E2E_SIMULATOR"] == "true"))
    func `restarts and removes a released generic simulator`() async throws {
        try #require(WendyE2EMachine.cli.isLocal && WendyE2EMachine.current.os == .linux)
        try #require(WendyE2EEnvironment.isolation == .perTest && !WendyE2EEnvironment.parallel)
        try #require(WendyE2EMachine.agent.isLocal && WendyE2EEnvironment.deviceAddress == nil)
        let repo = try #require(WendyE2EEnvironment.cliRepoDirectory)
        let script = LocalCLIAssertions.quote(repo + "/swift/Scripts/E2ESimulator.py")
        let name = "e2e-" + UUID().uuidString.prefix(12).lowercased()
        let fixture = "python3 -I -u " + script + " " + name
        let scenario = CLIAndAgentScenario(
            before: { cli, _ in try await cli.sh(fixture + " prepare") },
            after: { cli, _ in try await cli.sh(fixture + " cleanup") }
        )
        try await scenario.run(authenticated: false) { cli, _ in
            try await cli.sh(fixture + " lifecycle")
        }
    }
}
