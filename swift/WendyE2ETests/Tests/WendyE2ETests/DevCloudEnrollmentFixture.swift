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

    static var cloudInfoEnabled: Bool {
        self.enabled
            && ProcessInfo.processInfo.environment["WENDY_E2E_DEV_CLOUD_INFO"] == "true"
    }

    static func run(
        cloudInfo: Bool = false,
        filePath: String = #filePath,
        function: String = #function,
        line: Int = #line
    ) async throws {
        try #require(WendyE2EEnvironment.isolation == .perTest)
        let directory = try #require(ProcessInfo.processInfo.environment["WENDY_E2E_AGENT_BIN_DIR"])
        let artifacts = try WendyE2ERecorder(filePath: filePath, function: function, line: line)
            .testDirectoryPath
        let script =
            AuthModesFixture.root + "/swift/Scripts/Fixtures/dev-cloud-enrollment/"
            + (cloudInfo ? "cloud_info.py" : "journey.py")
        let marker =
            cloudInfo
            ? "Cloud-selected enrolled info and normal signed retirement verified"
            : "Disposable Dev Agent identity, signed retirement and Open reset verified"
        let command =
            [
                "python3", "-IB", script, "--agent", directory + "/wendy-agent", "--artifacts",
                artifacts,
            ]
            .map(AuthModesFixture.quote).joined(separator: " ")
            + " --cli \"$(command -v wendy)\""
        try await CLIAndAgentScenario().run(
            filePath: filePath,
            function: function,
            line: line
        ) { cli, _ in
            try await cli.sh(command) { result in
                if cloudInfo {
                    // A marker must never turn a route, policy or cleanup failure known.
                    try #require(result.status.isSuccess)
                    try #require(result.stderr.isEmpty)
                    try #require(result.stdout.contains(marker))
                } else {
                    #expect(result.status.isSuccess)
                    #expect(result.stderr.isEmpty)
                    #expect(result.stdout.contains(marker))
                }
            }
            if cloudInfo {
                let data = try Data(
                    contentsOf: URL(fileURLWithPath: artifacts + "/dev-cloud-info.json")
                )
                try DevCloudInfoAssertions.check(data)
            }
        }
    }
}
