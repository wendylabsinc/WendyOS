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
        #if os(Linux)
            try await withSimulator { cli, storage, ports in
                let original = try await storage.create(cli)
                let release = try SimulatorStorage.prefixHash(storage.disk, bytes: 7_383_041_024)
                try #require(
                    release == "317f917e3975216a5e0850d656061a5bb02b339da1557a0b8680363206a430ff"
                )
                try await storage.boots(cli, original: original, portCheck: ports)
                try await storage.remove(cli, original: original)
            }
        #else
            throw AppTerminalError("Linux simulator required")
        #endif
    }

    #if os(Linux)
        /// Interrupt after the real detached start. The after-hook must also recover a start
        /// that never wrote a receipt, without treating a stale receipt as missing.
        @Test(
            .enabled(
                if: ProcessInfo.processInfo.environment["WENDY_E2E_SIMULATOR"] == "true"
                    && ProcessInfo.processInfo.environment["WENDY_E2E_SIMULATOR_CLEANUP_CONTROL"]
                        == "true"
            )
        )
        func `checks failed start ownership before simulator cleanup`() async throws {
            try await withSimulator { cli, storage, _ in
                let work = try #require(cli.workingDirectory)
                let image = try #require(
                    ProcessInfo.processInfo.environment["WENDY_E2E_SIMULATOR_IMAGE"]
                )
                for hasReceipt in [false, true] {
                    if hasReceipt {
                        try storage.stageRelease(cli, image: URL(fileURLWithPath: image))
                    }
                    let original = try await storage.create(cli)
                    _ = try await storage.run(cli, storage.startArguments)
                    try storage.checkInterruptedStart(
                        work: work,
                        mac: original.mac,
                        hasReceipt: hasReceipt
                    )
                }
            }
        }

        private func withSimulator(
            filePath: String = #filePath,
            function: String = #function,
            line: Int = #line,
            _ body:
                @escaping @Sendable (WendyE2ESession, SimulatorStorage, String) async throws -> Void
        ) async throws {
            try #require(WendyE2EMachine.cli.isLocal && WendyE2EMachine.current.os == .linux)
            try #require(WendyE2EEnvironment.isolation == .perTest && !WendyE2EEnvironment.parallel)
            try #require(WendyE2EMachine.agent.isLocal)
            let repo = try #require(WendyE2EEnvironment.cliRepoDirectory)
            let verifyAgent = try Self.managedAgentCheck()
            let script = LocalCLIAssertions.quote(repo + "/swift/Scripts/E2ESimulator.py")
            let name = "e2e-" + UUID().uuidString.prefix(12).lowercased()
            let fixture = "python3 -I -u " + script + " " + name
            let storage = try SimulatorStorage(name: name, parent: URL(fileURLWithPath: "/tmp"))
            let scenario = CLIAndAgentScenario(
                before: { cli, _ in
                    if let verifyAgent {
                        try await HTTPAppFixture.verifyManagedAgent(cli, verifyAgent)
                    }
                    try await cli.sh(fixture + " preflight")
                    let image = try #require(
                        ProcessInfo.processInfo.environment["WENDY_E2E_SIMULATOR_IMAGE"]
                    )
                    try storage.stageRelease(cli, image: URL(fileURLWithPath: image))
                },
                after: { cli, _ in try storage.cleanup(work: #require(cli.workingDirectory)) }
            )
            try await scenario.run(authenticated: false, filePath: filePath, function: function, line: line) { cli, _ in
                try await body(cli, storage, fixture + " ports")
            }
        }

    #endif

    private static func managedAgentCheck() throws -> [String]? {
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
        return ["simulator", run, pid]
    }
}
