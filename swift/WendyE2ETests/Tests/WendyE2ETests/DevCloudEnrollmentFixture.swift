import Foundation
import Testing
import WendyE2ETesting

/// One separately authorized Dev enrollment, using an access-only CLI fixture.
enum DevCloudEnrollmentFixture {
    static var enabled: Bool {
        #if os(Linux)
            ProcessInfo.processInfo.environment["WENDY_E2E_DEV_ENROLLMENT"] == "true"
                && WendyE2EMachine.cli.isLocal && WendyE2EMachine.agent.isLocal
        #else
            false
        #endif
    }

    static func run(
        filePath: String = #filePath,
        function: String = #function,
        line: Int = #line
    ) async throws {
        try #require(WendyE2EEnvironment.isolation == .perTest)
        let directory = try #require(ProcessInfo.processInfo.environment["WENDY_E2E_AGENT_BIN_DIR"])
        let artifacts = try WendyE2ERecorder(filePath: filePath, function: function, line: line)
            .testDirectoryPath
        let script =
            CLIAndAgentScenario.repositoryRootDirectoryURL()
            .appendingPathComponent("swift/Scripts/Fixtures/dev-cloud-enrollment/journey.py").path
        let command =
            [
                "python3", "-IB", script, "--agent", directory + "/wendy-agent", "--artifacts",
                artifacts,
            ]
            .map(LocalCLIAssertions.quote).joined(separator: " ")
            + " --cli \"$(command -v wendy)\""
        try await CLIAndAgentScenario().run(
            filePath: filePath,
            function: function,
            line: line
        ) { cli, _ in
            #if os(Linux) || os(macOS)
                try await DevCloudEnrollmentProjection.withCleanup(
                    home: try #require(cli.env["HOME"]),
                    work: try #require(cli.workingDirectory),
                    configDirectory: try #require(cli.env["WENDY_CONFIG_DIR"]),
                    source: try #require(WendyE2EEnvironment.cliAuthConfigPath)
                ) {
                    try await cli.sh(command) { result in
                        #expect(result.status.isSuccess)
                        #expect(result.stderr.isEmpty)
                        #expect(
                            result.stdout.contains(
                                "Disposable Dev Agent identity, signed retirement and Open reset verified"
                            )
                        )
                    }
                }
            #else
                throw AppTerminalError("Dev enrollment requires the disposable Linux fixture")
            #endif
        }
    }
}
