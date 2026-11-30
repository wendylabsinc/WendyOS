import Foundation
import Testing
import WendyE2ETesting

/// One local direct-build journey; Docker observations never replace Wendy execution.
struct StagefileLLBFixture: Sendable {
    static let dockerRoot = ProcessInfo.processInfo.environment["WENDY_E2E_LLB_DOCKER_ROOT"]
        .flatMap { $0.isEmpty ? nil : $0 }
    static var enabled: Bool {
        dockerRoot != nil && WendyE2EMachine.cli.isLocal && WendyE2EMachine.cli.os == .linux
            && WendyE2EEnvironment.isolation == .perTest && !WendyE2EEnvironment.parallel
    }

    let id = "e2e-llb-" + UUID().uuidString.lowercased()
    private let repo = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
        .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        .deletingLastPathComponent()
    private var script: String {
        repo.appendingPathComponent(".github/ci-tests/stagefile-llb/fixture.py").path
    }

    var scenario: CLIAndAgentScenario {
        CLIAndAgentScenario(
            before: { cli, _ in
                try #require(
                    Self.enabled,
                    "Requires local Linux, per-test isolation and a private Docker root"
                )
                try await command(
                    cli,
                    [
                        "prepare", id,
                        repo.appendingPathComponent("Examples/IsolatedServices/api").path,
                    ]
                )
            },
            after: { cli, _ in try await command(cli, ["cleanup", id]) }
        )
    }

    func build(_ cli: WendyE2ESession) async throws {
        let work = try #require(cli.workingDirectory)
        let root = work + "/" + id
        let variables = [
            "DOCKER_CONFIG": root + "/docker-config", "BUILDX_CONFIG": root + "/buildx",
            "WENDY_CONFIG_DIR": root + "/config", "XDG_CACHE_HOME": root + "/cache",
            "WENDY_BUILDX_BUILDER": id,
            "WENDY_RUN_NO_CLOUD_FALLBACK": "1", "WENDY_ANALYTICS": "false",
            "WENDY_NO_UPDATE_CHECK": "1", "WENDY_SECRET_STORE": "file", "CI": "1", "NO_COLOR": "1",
        ]
        let environment = variables.sorted { $0.key < $1.key }
            .map { "\($0.key)=\(LocalCLIAssertions.quote($0.value))" }.joined(separator: " ")
        // Build can proceed without an Agent. An explicit closed loopback target
        // prevents discovery/provider selection; the manifest fixes linux/arm64.
        try await cli.sh(
            "cd \(LocalCLIAssertions.quote(root + "/project")) && env \(environment) "
                + "wendy --device 127.0.0.1:1 build --builder docker --stagefile-backend llb </dev/null"
        ) { result in
            try result.requireSuccess()
            try #require(
                (result.stdout + result.stderr).contains("Building Stagefile with direct LLB")
            )
        }
    }

    func assertImageAndHTTP(_ cli: WendyE2ESession, revision: String) async throws {
        try await command(cli, ["verify", revision])
    }

    func editSource(_ cli: WendyE2ESession) async throws {
        try await command(cli, ["edit"])
    }

    private func command(_ cli: WendyE2ESession, _ arguments: [String]) async throws {
        let args = ([script] + arguments).map(LocalCLIAssertions.quote).joined(separator: " ")
        try await cli.sh("python3 -I " + args)
    }
}
