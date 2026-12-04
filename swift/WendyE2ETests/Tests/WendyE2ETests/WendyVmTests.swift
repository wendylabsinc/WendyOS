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
        try #require(WendyE2EMachine.agent.isLocal)
        let repo = try #require(WendyE2EEnvironment.cliRepoDirectory)
        let verifyAgent = try Self.managedAgentCheck(repo: repo)
        let script = LocalCLIAssertions.quote(repo + "/swift/Scripts/E2ESimulator.py")
        let name = "e2e-" + UUID().uuidString.prefix(12).lowercased()
        let fixture = "python3 -I -u " + script + " " + name
        let scenario = CLIAndAgentScenario(
            before: { cli, _ in
                if let verifyAgent { try await cli.sh(verifyAgent) }
                try await cli.sh(fixture + " prepare")
            },
            after: { cli, _ in try await cli.sh(fixture + " cleanup") }
        )
        try await scenario.run(authenticated: false) { cli, _ in
            #if os(Linux) || os(macOS)
                let storage = try SimulatorStorage(name: name, parent: URL(fileURLWithPath: "/tmp"))
                let original = try await storage.create(cli)
                try await cli.sh(fixture + " boots")
                try await storage.remove(cli, original: original)
            #else
                throw AppTerminalError("Linux simulator required")
            #endif
        }
    }

    private static func managedAgentCheck(repo: String) throws -> String? {
        let env = ProcessInfo.processInfo.environment
        for key in ["WENDY_DEVICE", "WENDY_AGENT_SOCKET", "WENDY_BROKER_URL"] {
            try #require((env[key] ?? "").isEmpty, "Unset \(key) for the named simulator")
        }
        let pid = env["WENDY_E2E_MANAGED_DATA_PID"] ?? ""
        guard let address = WendyE2EEnvironment.deviceAddress else {
            try #require(pid.isEmpty)
            return nil
        }
        try #require(address == HTTPAppFixture.managedSelector && WendyE2EEnvironment.coverage)
        try #require((Int(pid) ?? 0) > 1)
        let run = try #require(WendyE2EEnvironment.runDirectory)
        let script = repo + "/.github/ci-tests/http-app-loop/verify_managed_agent.py"
        return "python3 -I "
            + [script, "--simulator-agent", run, pid].map(LocalCLIAssertions.quote).joined(
                separator: " "
            )
    }
}
