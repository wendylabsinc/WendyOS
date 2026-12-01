import Foundation
import Testing
import WendyE2ETesting

struct TelemetryEpisodeFixture {
    struct Episode: Decodable {
        let id, name, state: String
        let sources: [String]?
        let campaign_name, trigger_reason: String?
    }

    struct Inventory: Decodable {
        let episodes, in_progress: [Episode]
    }

    struct Status: Decodable {
        let in_progress: [Episode]?
        let reports_in_progress: Bool
    }

    static var available: Bool {
        WendyE2EMachine.current.os == .linux && WendyE2EMachine.cli.isLocal && WendyE2EMachine.agent.isLocal
            && WendyE2EEnvironment.isolation == .perTest && !WendyE2EEnvironment.parallel
            && managedPID != nil && port != nil
    }

    static func acceptsCompletedDownloadRepeat(_ result: WendyE2EShellResult) -> Bool {
        result.status.exitCode == 0
            || (result.status.exitCode == 1 && result.readableStderr.contains("destination already exists"))
    }

    let name: String

    init(name: String = "e2e-telemetry-" + UUID().uuidString.lowercased()) {
        self.name = name
    }

    func run(
        filePath: String = #filePath, function: String = #function, line: Int = #line,
        _ body: @Sendable (WendyE2ESession, Episode) async throws -> Void
    ) async throws {
        try await withPrivateStore(cleanup: cleanUp, filePath: filePath, function: function, line: line) { cli in
            let started: Episode = try await json(cli, "record --source telemetry --name \(name)")
            try #require(started.name == name && started.state == "recording")
            try Self.requireSafeID(started.id)
            try await body(cli, started)
        }
    }

    func withPrivateStore(
        checkBaseline: (@Sendable (WendyE2ESession) async throws -> Void)? = nil,
        cleanup: @escaping @Sendable (WendyE2ESession) async throws -> Void,
        filePath: String, function: String, line: Int,
        _ body: @Sendable (WendyE2ESession) async throws -> Void
    ) async throws {
        let scenario = CLIAndAgentScenario(after: { cli, _ in
            let work = try #require(cli.workingDirectory)
            let workspace = URL(fileURLWithPath: work).appendingPathComponent(name)
            guard FileManager.default.fileExists(atPath: workspace.path) else { return }
            defer {
                do { try FileManager.default.removeItem(at: workspace) }
                catch { Issue.record("Could not remove the owned download directory: \(error)") }
            }
            do {
                try await cleanup(cli)
            } catch {
                Issue.record("Exact telemetry episode cleanup failed for \(name): \(error)")
                throw error
            }
        })
        try await scenario.run(authenticated: false, filePath: filePath, function: function, line: line) { cli, _ in
            let pid = try #require(Self.managedPID)
            let port = try #require(Self.port)
            let attempt = try #require(WendyE2EEnvironment.runDirectory)
            let processEnv = try Data(contentsOf: URL(fileURLWithPath: "/proc/\(pid)/environ"))
            let store = Data("WENDY_DATA_DIR=\(attempt)/managed-agent/config/episodes".utf8)
            try #require(processEnv.split(separator: 0).contains(store))
            // Both direct port candidates must belong to this runner if they are listening.
            try await cli.sh("""
                set -eu
                test -z "${WENDY_AGENT_SOCKET:-}"
                ss -H -ltnp 'sport = :\(port)' | awk 'index($0,"pid=\(pid),")==0 {bad=1} END {exit (!NR || bad)}'
                ss -H -ltnp 'sport = :\(Int(port) + 1)' | awk 'index($0,"pid=\(pid),")==0 {bad=1} END {exit bad}'
                """)
            let baseline: Inventory = try await json(cli, "episodes")
            try #require(baseline.episodes.isEmpty && baseline.in_progress.isEmpty)
            try await checkBaseline?(cli)
            // Creating this directory arms exact-name cleanup before the first mutation.
            try await cli.sh("mkdir \(name)")
            try await body(cli)
        }
    }

    func stop(_ cli: WendyE2ESession, _ owned: Episode) async throws {
        let status: Status = try await json(cli, "status")
        try #require(status.reports_in_progress && status.in_progress?.count == 1)
        let active = try #require(status.in_progress?.first)
        try #require(active.id == owned.id && active.name == name && active.state == "recording")
        #expect(active.sources == ["telemetry"])
        let sealed: Episode = try await json(cli, "stop")
        try #require(sealed.id == owned.id && sealed.name == name && sealed.state == "complete")
    }

    func command(_ args: String) throws -> String {
        let port = try #require(Self.port)
        return "wendy --device 127.0.0.1:\(port) --json data \(args)"
    }

    func json<T: Decodable & Sendable>(_ cli: WendyE2ESession, _ args: String) async throws -> T {
        try await cli.sh(command(args)) { result in
            try result.requireSuccess()
            return try JSONDecoder().decode(T.self, from: Data(result.stdout.utf8))
        }
    }

    private static var managedPID: Int? {
        ProcessInfo.processInfo.environment["WENDY_E2E_MANAGED_DATA_PID"].flatMap(Int.init).flatMap { $0 > 1 ? $0 : nil }
    }

    private static var port: UInt16? {
        let parts = WendyE2EEnvironment.deviceAddress?.split(separator: ":")
        guard let parts, parts.count == 2, parts[0] == "127.0.0.1",
              let port = UInt16(parts[1]), port > 0, port < UInt16.max else { return nil }
        return port
    }

    static func requireSafeID(_ id: String) throws {
        try #require(!id.isEmpty && id.utf8.allSatisfy {
            (48...57).contains($0) || (65...90).contains($0) || (97...122).contains($0) || $0 == 45
        })
    }

    private func cleanUp(_ cli: WendyE2ESession) async throws {
        var inventory: Inventory = try await json(cli, "episodes")
        if let active = inventory.in_progress.first(where: { $0.name == name }) {
            try await stop(cli, active)
            inventory = try await json(cli, "episodes")
        }
        try await deleteFinalizedEpisodes(cli, inventory: inventory)
    }

    func deleteFinalizedEpisodes(_ cli: WendyE2ESession, inventory: Inventory) async throws {
        let owned = inventory.episodes.filter { $0.name == name }
        try #require(owned.count <= 1)
        if let episode = owned.first {
            try Self.requireSafeID(episode.id)
            struct Deletion: Decodable {
                let deleted: Bool
                let episode: Episode
            }
            let result: Deletion = try await json(cli, "delete --force \(episode.id)")
            try #require(result.deleted && result.episode.id == episode.id && result.episode.name == name)
        }
        let final: Inventory = try await json(cli, "episodes")
        try #require(final.episodes.isEmpty && final.in_progress.isEmpty)
    }
}
