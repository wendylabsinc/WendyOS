import Foundation
import Testing
import WendyE2ETesting

extension SourceBuildFixture {
    func exerciseServiceRecovery(_ cli: WendyE2ESession) async throws {
        let directory = try #require(cli.workingDirectory)
        let project = URL(fileURLWithPath: directory).appendingPathComponent(id)
        try ServiceBuildRecovery.prepare(at: project, port: port)
        try await FirstAppFixture.validate(cli, path: id + "/wendy.json")
        let peer = try await startPeer(cli)

        let run =
            "\(command) run --prefix \(id) --device 127.0.0.1:50051 --builder docker "
            + "--skip-cloud-registration --no-restart --keep-going --detach --json </dev/null"
        let partial = try await cli.sh(run) { $0 }
        try Self.requirePartialServiceFailure(
            exit: partial.status.exitCode,
            stdout: partial.normalizedStdout,
            stderr: partial.normalizedStderr
        )
        try await requireServiceInventory(cli, roles: ["api"])
        try await ServiceBuildRecovery.observe(cli, app: id, port: port, partial: true)
        try await requirePeer(cli, processID: peer)

        try Data(("backend-" + id).utf8).write(
            to: project.appendingPathComponent("backend/backend-release.txt"),
            options: .withoutOverwriting
        )
        let group = try await cli.sh(run) { result in
            try result.requireSuccess()
            return try JSONDecoder().decode(
                HTTPAppFixture.RunResult.self,
                from: Data(result.stdout.utf8)
            )
        }
        try #require(
            group.status == "started" && group.readiness == "not_checked" && group.app == id
        )
        try #require(["127.0.0.1", "127.0.0.1:50051"].contains(group.device))
        let endpoints = try #require(group.endpoints)
        let roles = ["api", "backend", "worker"]
        try #require(endpoints.count == roles.count)
        for (index, role) in roles.enumerated() {
            try #require(
                endpoints.contains {
                    $0.app == id + "_" + role && $0.url == "http://127.0.0.1:\(port + index)"
                }
            )
        }
        try await requireServiceInventory(cli, roles: roles)
        try await ServiceBuildRecovery.observe(cli, app: id, port: port, partial: false)
        try await requirePeer(cli, processID: peer)
    }

    private func requireServiceInventory(_ cli: WendyE2ESession, roles: [String]) async throws {
        struct Group: Decodable {
            struct Service: Decodable { let name, runningState: String }
            let name: String
            let version, runningState: String?
            let services: [Service]?
        }
        let groups = try await cli.sh("\(command) --json --device 127.0.0.1:50051 device apps list")
        { result in
            try result.requireSuccess()
            return try JSONDecoder().decode([Group].self, from: Data(result.stdout.utf8))
        }.filter { $0.name == id }
        try #require(
            groups.count == 1 && groups[0].runningState == "RUNNING" && groups[0].version == "1.0.0"
        )
        let services = try #require(groups[0].services)
        try #require(
            services.map(\.name).sorted() == roles.sorted()
                && services.allSatisfy { $0.runningState == "RUNNING" }
        )
    }

    private static func requirePartialServiceFailure(
        exit: Int?,
        stdout: String,
        stderr: String
    ) throws {
        try #require(exit == 6 && stdout.isEmpty)
        let summary =
            "Partial deploy: 1 deploying, 1 failed (backend), 1 skipped (failed dependency: worker)."
        try #require(stderr.split(separator: "\n").contains(Substring(summary)))
        try #require(stderr.contains("COPY backend-release.txt release"))
        try #require(
            stderr.split(separator: "\n").contains {
                $0.contains("backend-release.txt") && $0.contains("not found")
            }
        )
        let last = try #require(stderr.split(separator: "\n").last)
        let detail = try JSONDecoder().decode(FailureEnvelope.self, from: Data(last.utf8)).error
        try #require(
            detail.exit == 6 && detail.code == "build_failed"
                && detail.message.contains("service backend:")
        )
    }
}
