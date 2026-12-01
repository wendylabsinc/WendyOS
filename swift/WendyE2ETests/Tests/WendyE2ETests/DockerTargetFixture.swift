import Foundation
import Testing
import WendyE2ETesting

/// Local provider run; shares the direct-build journey's private daemon runtime.
struct DockerTargetFixture: Sendable {
    static var enabled: Bool { StagefileLLBFixture.enabled }

    let id = "e2e-docker-" + UUID().uuidString.lowercased()
    private var script: String {
        URL(fileURLWithPath: #filePath).deletingLastPathComponent()
            .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
            .deletingLastPathComponent()
            .appendingPathComponent(".github/ci-tests/docker-target/docker_target.py").path
    }

    var scenario: CLIAndAgentScenario {
        CLIAndAgentScenario(
            before: { cli, _ in
                try #require(
                    Self.enabled,
                    "Requires serial per-test Linux and a private Docker root"
                )
                try await command(cli, ["prepare", id])
            },
            after: { cli, _ in try await command(cli, ["cleanup", id]) }
        )
    }

    func run(_ cli: WendyE2ESession, revision: String) async throws {
        let work = try #require(cli.workingDirectory)
        let root = work + "/" + id
        let variables = [
            "DOCKER_CONFIG": root + "/docker-config", "BUILDX_CONFIG": root + "/buildx",
            "WENDY_CONFIG_DIR": root + "/config", "XDG_CACHE_HOME": root + "/cache",
            "WENDY_RUN_NO_CLOUD_FALLBACK": "1", "WENDY_ANALYTICS": "false",
            "WENDY_NO_UPDATE_CHECK": "1", "WENDY_SECRET_STORE": "file", "CI": "1", "NO_COLOR": "1",
        ]
        let environment = variables.sorted { $0.key < $1.key }
            .map { "\($0.key)=\(LocalCLIAssertions.quote($0.value))" }.joined(separator: " ")
        let result = try await cli.sh(
            "cd \(LocalCLIAssertions.quote(root + "/project")) && env \(environment) "
                + "wendy run --device docker </dev/null"
        ) { $0 }
        try result.requireSuccess()
        // Keep each real CLI stream independently for exact application-output
        // checks alongside the stopped container's actual source and logs.
        try await LocalCLIAssertions.write(
            cli,
            path: root + "/\(revision).stdout",
            text: result.stdout
        )
        try await LocalCLIAssertions.write(
            cli,
            path: root + "/\(revision).stderr",
            text: result.stderr
        )
        try await command(cli, ["verify", id, revision])
    }

    func editSource(_ cli: WendyE2ESession) async throws {
        try await command(cli, ["edit", id])
    }

    private func command(_ cli: WendyE2ESession, _ arguments: [String]) async throws {
        let args = ([script] + arguments).map(LocalCLIAssertions.quote).joined(separator: " ")
        try await cli.sh("python3 -I " + args)
    }
}
