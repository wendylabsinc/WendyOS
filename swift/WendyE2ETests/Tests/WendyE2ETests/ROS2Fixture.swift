import Foundation
import Testing
import WendyE2ETesting

actor ROS2Fixture {
    let app = "e2e-ros-" + UUID().uuidString.lowercased()
    private static let repo = URL(fileURLWithPath: #filePath)
        .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        .deletingLastPathComponent().deletingLastPathComponent()
    private var initial: [HTTPAppFixture.App]?
    nonisolated var command: String {
        "env WENDY_RUN_NO_CLOUD_FALLBACK=1 WENDY_BUILDX_BUILDER=\(app) "
            + "DOCKER_HOST=unix:///run/docker.sock wendy --device 127.0.0.1:50051"
    }

    func prepare(_ cli: WendyE2ESession, agent: WendyE2ESession) async throws {
        try #require(cli.machine.isLocal && cli.machine.os == .linux)
        try #require(agent.machine.isLocal && agent.machine.os == .linux)
        try #require(WendyE2EEnvironment.deviceAddress == HTTPAppFixture.managedSelector)
        try #require(WendyE2EEnvironment.isolation == .perTest && !WendyE2EEnvironment.parallel)
        let env = ProcessInfo.processInfo.environment
        for key in [
            "WENDY_AGENT_SOCKET", "DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_CONFIG", "BUILDX_CONFIG",
            "CONTAINERD_ADDRESS", "CONTAINERD_NAMESPACE", "BUILDKIT_HOST",
        ] {
            try #require((env[key] ?? "").isEmpty, "Unexpected runtime override: \(key)")
        }
        let verifier = Self.repo.appendingPathComponent(
            ".github/ci-tests/http-app-loop/verify_managed_agent.py"
        )
        let args = [
            verifier.path, try #require(WendyE2EEnvironment.runDirectory),
            try #require(WendyE2EEnvironment.agentBinDirectory),
        ]
        try await cli.sh("python3 -I " + args.map(LocalCLIAssertions.quote).joined(separator: " "))
        let apps = try await inventory(cli)
        try #require(!apps.contains { $0.name == app })
        try await runtime(cli, "prepare")
        initial = apps
    }

    func deploy(_ cli: WendyE2ESession) async throws {
        try await cli.sh(
            "\(command) run --prefix \(app) --builder docker --skip-cloud-registration --detach --no-restart </dev/null"
        )
        let apps = try await inventory(cli)
        try #require(
            apps.filter { $0.name == app && $0.version == "1.0.0" && $0.runningState == "RUNNING" }
                .count == 1
        )
        try #require(apps.filter { $0.name != app } == initial)
        try await runtime(cli, "services")
    }

    func requireNodes(_ cli: WendyE2ESession) async throws {
        struct Node: Decodable {
            let name, namespace: String
            let rmw: String?
        }
        for _ in 0..<8 {
            let text = try await output(cli, "\(command) device ros2 nodes --json")
            let nodes = try JSONDecoder().decode([Node].self, from: Data(text.utf8))
            let names = nodes.filter { $0.namespace == "/" && $0.rmw == "rmw_cyclonedds_cpp" }.map(
                \.name
            )
            if names.contains("talker") && names.contains("listener") { return }
            try await Task.sleep(for: .milliseconds(500))
        }
        try #require(Bool(false), "Both example nodes must be discovered in the app's DDS graph")
    }

    func requireLogMatch(_ cli: WendyE2ESession, _ sequences: [Int]) async throws {
        for _ in 0..<6 {
            let text = try await output(
                cli,
                "\(command) --json device logs --app \(app) --tail 150 --no-follow"
            )
            let entries = try HTTPAppFixture.decodeLogs(text)
            try #require(
                entries.allSatisfy {
                    $0.service == app + "_talker" || $0.service == app + "_listener"
                }
            )
            if Self.matchedSequence(entries, app: app, sequences: sequences) { return }
            try await Task.sleep(for: .seconds(1))
        }
        try #require(Bool(false), "No echoed sequence appeared in both owned services' logs")
    }

    static func matchedSequence(
        _ entries: [HTTPAppFixture.LogEntry],
        app: String,
        sequences: [Int]
    ) -> Bool {
        sequences.contains { n in
            entries.contains {
                $0.service == app + "_talker"
                    && $0.body.hasSuffix("Publishing: 'Hello World: \(n)'")
            }
                && entries.contains {
                    $0.service == app + "_listener"
                        && $0.body.hasSuffix("I heard: [Hello World: \(n)]")
                }
        }
    }

    func remove(_ cli: WendyE2ESession) async throws {
        try await cli.sh("\(command) --json device apps remove \(app) --force --cleanup")
        try #require(try await inventory(cli) == initial)
    }

    func cleanUp(_ cli: WendyE2ESession) async throws {
        guard let initial else { return }
        var errors: [String] = []
        do {
            if try await inventory(cli).contains(where: { $0.name == app }) {
                try await remove(cli)
            }
        } catch { errors.append("remove app: \(error)") }
        do { try await runtime(cli, "cleanup") } catch { errors.append("runtime: \(error)") }
        do { try #require(try await inventory(cli) == initial) } catch {
            errors.append("inventory: \(error)")
        }
        try #require(errors.isEmpty, "\(errors)")
    }

    func runtime(_ cli: WendyE2ESession, _ phase: String) async throws {
        let script = Self.repo.appendingPathComponent("swift/Scripts/E2EROS2Fixture.py")
        try await cli.sh("python3 -I \(LocalCLIAssertions.quote(script.path)) \(app) \(phase)")
    }

    func output(_ cli: WendyE2ESession, _ command: String) async throws -> String {
        try await cli.sh(command) { result in
            try result.requireSuccess()
            return result.stdout
        }
    }

    private func inventory(_ cli: WendyE2ESession) async throws -> [HTTPAppFixture.App] {
        let text = try await output(cli, "\(command) --json device apps list")
        return try JSONDecoder().decode([HTTPAppFixture.App].self, from: Data(text.utf8))
            .sorted { $0.name < $1.name }
    }
}
