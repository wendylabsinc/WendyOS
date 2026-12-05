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

    enum DeviceObservation {
        case accessOpen, accessEnrolled, readOnlyInfo

        private var arguments: [String] {
            switch self {
            case .accessOpen, .accessEnrolled: ["device", "access"]
            case .readOnlyInfo: ["device", "info", "--read-only"]
            }
        }

        func check(_ output: String) throws {
            let fields = try WendyFixtureJSON.object(Data(output.utf8), requireUniqueKeys: true)
            switch self {
            case .accessOpen:
                guard fields["shape"] as? String == "open" else {
                    throw AppTerminalError("Expected Open access on the owned Agent")
                }
            case .accessEnrolled:
                guard fields["shape"] as? String == "enrolled" else {
                    throw AppTerminalError("Expected Enrolled access on the owned Agent")
                }
            case .readOnlyInfo:
                guard fields["os"] as? String == "ubuntu",
                    fields["cpuArchitecture"] as? String == "arm64"
                else { throw AppTerminalError("Read-only info differs from the disposable Ubuntu Agent") }
            }
        }

        func read(
            cli: WendyE2ESession,
            binary: URL,
            port: UInt16,
            environment: [String: String]
        ) async throws {
            let result = try await cli.run(
                executable: binary.path,
                arguments: ["--json", "--device", "127.0.0.1:\(port)"] + arguments,
                environment: environment,
                timeoutSeconds: 10,
                requireUTF8: true,
                recording: .privateCommand
            )
            guard !result.timedOut else { throw AppTerminalError("Device observation timed out") }
            try result.requireSuccess()
            guard !result.stdout.contains("PRIVATE KEY"), !result.stderr.contains("PRIVATE KEY") else {
                throw AppTerminalError("Private material in the device response")
            }
            try check(result.stdout)
        }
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
        let processRunner = URL(fileURLWithPath: try WendyE2ESession.processRunnerPath())
        let receiptTool = processRunner.deletingLastPathComponent()
            .appendingPathComponent("swift-e2e-testing")
        guard FileManager.default.isExecutableFile(atPath: receiptTool.path) else {
            throw AppTerminalError("Swift Dev enrollment receipt tool is unavailable")
        }
        let script =
            CLIAndAgentScenario.repositoryRootDirectoryURL()
            .appendingPathComponent("swift/Scripts/Fixtures/dev-cloud-enrollment/journey.py").path
        let command =
            [
                "python3", "-IB", script, "--agent", directory + "/wendy-agent", "--artifacts",
                artifacts, "--receipt-tool", receiptTool.path,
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
                    #if os(Linux)
                        if ProcessInfo.processInfo.environment["WENDY_E2E_NATIVE_DEV_ENROLLMENT"] == "true" {
                            try await DevCloudSignedJourney.run(cli: cli, agentBin: URL(fileURLWithPath: directory),
                                artifacts: URL(fileURLWithPath: artifacts))
                            return
                        }
                    #endif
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
