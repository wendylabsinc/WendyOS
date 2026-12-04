import Foundation
import Testing
import WendyE2ETesting

actor ROS2Fixture {
    let app = "e2e-ros-" + UUID().uuidString.lowercased()
    private static let repo = URL(fileURLWithPath: #filePath)
        .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        .deletingLastPathComponent().deletingLastPathComponent()
    private let deviceBus: Bool

    init(deviceBus: Bool = false) {
        self.deviceBus = deviceBus
    }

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
        let runDirectory = try #require(WendyE2EEnvironment.runDirectory)
        let bin = try #require(WendyE2EEnvironment.agentBinDirectory)
        try await HTTPAppFixture.verifyManagedAgent(cli, ["verify", runDirectory, bin])
        let apps = try await inventory(cli)
        try #require(!apps.contains { $0.name == app })
        if deviceBus {
            try #require(apps.isEmpty)
            try await runtime(cli, "device-bus-prepare", argument: runDirectory)
        } else {
            try await runtime(cli, "prepare")
        }
        initial = apps
    }

    func deploy(_ cli: WendyE2ESession) async throws {
        try await deployApp(cli)
        #if os(Linux)
            let before = try await ROS2ServiceProcesses.lifetimes(cli, app: app)
            let inspection = try await runtime(cli, deviceBus ? "device-bus-services" : "services")
            let row = try #require(inspection.split(separator: "\n").last)
            let inspected = try JSONDecoder().decode([String: Int].self, from: Data(row.utf8))
            try await ROS2ServiceProcesses.verify(
                cli, app: app, deviceBus: deviceBus, before: before, inspected: inspected
            )
        #else
            throw CocoaError(.featureUnsupported)
        #endif
    }

    func deployApp(_ cli: WendyE2ESession) async throws {
        try await cli.sh(
            "\(command) run --prefix \(app) --builder docker --skip-cloud-registration --detach --no-restart </dev/null"
        )
        let apps = try await inventory(cli)
        try #require(
            apps.filter { $0.name == app && $0.version == "1.0.0" && $0.runningState == "RUNNING" }
                .count == 1
        )
        try #require(apps.filter { $0.name != app } == initial)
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
            if Self.matchedSequence(entries, app: app, sequences: sequences, recordedLines: deviceBus) { return }
            try await Task.sleep(for: .seconds(1))
        }
        try #require(Bool(false), "No echoed sequence appeared in both owned services' logs")
    }

    static func matchedSequence(
        _ entries: [HTTPAppFixture.LogEntry],
        app: String,
        sequences: [Int],
        recordedLines: Bool = false
    ) -> Bool {
        func endsWithMessage(_ body: String, _ message: String) -> Bool {
            if recordedLines && (body.last == "\n" || body.last == "\r\n") {
                return body.dropLast().hasSuffix(message)
            }
            return body.hasSuffix(message)
        }
        return sequences.contains { n in
            entries.contains {
                $0.service == app + "_talker"
                    && endsWithMessage($0.body, "Publishing: 'Hello World: \(n)'")
            }
                && entries.contains {
                    $0.service == app + "_listener"
                        && endsWithMessage($0.body, "I heard: [Hello World: \(n)]")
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

    func observeGraph(_ cli: WendyE2ESession, departed: Bool) async throws {
        #if os(Linux)
            let phase = departed ? "departed" : (deviceBus ? "device-bus-observe" : "observe")
            let script = Self.repo.appendingPathComponent("swift/Scripts/E2EROS2Fixture.py")
            let result = try await cli.run(
                executable: "/usr/bin/python3", arguments: ["-I", script.path, app, phase],
                timeoutSeconds: 100, requireUTF8: true
            )
            try result.requireSuccess()
            let observer = try JSONDecoder().decode(ROS2GraphObserver.self, from: Data(result.stdout.utf8))
            try await observer.wait(
                for: "/" + (app + "-observer").replacingOccurrences(of: "-", with: "_"),
                departed: departed, recorder: cli.recorder?.testDirectoryPath
            )
        #else
            throw CocoaError(.featureUnsupported)
        #endif
    }

    @discardableResult
    func runtime(_ cli: WendyE2ESession, _ phase: String, argument: String? = nil) async throws -> String {
        let script = Self.repo.appendingPathComponent("swift/Scripts/E2EROS2Fixture.py")
        let args = [script.path, app, phase] + [argument].compactMap { $0 }
        return try await output(cli, "python3 -I " + args.map(LocalCLIAssertions.quote).joined(separator: " "))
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
