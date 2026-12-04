import Foundation
import Testing
import WendyE2ETesting

actor SourceBuildFixture {
    static let enabled = ProcessInfo.processInfo.environment["WENDY_E2E_SOURCE_BUILD"] == "true"

    // The after hook also runs if before throws. Arm teardown only after all collision checks pass.
    private var initialInventory: [HTTPAppFixture.App]?
    let id = "e2e-src-" + UUID().uuidString.lowercased()
    private let device = "127.0.0.1:50051"
    let port: Int
    private var projectDirectories: [String] = []

    enum Project { case pythonTemplate, stagefileTutorial, dockerfileRecovery, serviceRecovery }
    private let project: Project

    init(project: Project = .pythonTemplate) {
        self.project = project
        self.port = project == .pythonTemplate ? Int.random(in: 20000...29999) : 8000
    }
    private let controlPort = Int.random(in: 30000...39999)
    private var control: String { id + "-peer" }
    var command: String {
        "env WENDY_RUN_NO_CLOUD_FALLBACK=1 WENDY_BUILDX_BUILDER=\(id) DOCKER_HOST=unix:///var/run/docker.sock XDG_CACHE_HOME=\"$HOME/cache-\(id)\" wendy"
    }

    func prepare(_ cli: WendyE2ESession, agent: WendyE2ESession) async throws {
        try #require(cli.machine.isLocal && cli.machine.os == .linux)
        try #require(agent.machine.isLocal && agent.machine.os == .linux)
        try #require(WendyE2EEnvironment.isolation == .perTest && !WendyE2EEnvironment.parallel)
        try #require(WendyE2EEnvironment.deviceAddress == device)
        let environment = ProcessInfo.processInfo.environment
        for key in [
            "WENDY_AGENT_SOCKET", "DOCKER_CONTEXT", "DOCKER_HOST", "DOCKER_CONFIG", "BUILDX_CONFIG",
        ] {
            try #require((environment[key] ?? "").isEmpty, "Unset \(key) in the isolated guest")
        }
        let run = try #require(WendyE2EEnvironment.runDirectory)
        let pidFile = LocalCLIAssertions.quote(run + "/managed-agent/pid")
        try await cli.sh(
            """
            set -eu
            pid=$(cat \(pidFile))
            test "$(cat "/proc/$pid/comm")" = wendy-agent
            ss -Hltpn 'sport = :50051' | grep -F "pid=$pid,"
            docker info >/dev/null
            ctr -n default version
            """
        )
        let before = try await inventory(cli)
        try #require(!before.contains { $0.name == id || $0.name == control })
        try await resources(cli, cleanup: false)

        initialInventory = before
    }

    func exercise(_ cli: WendyE2ESession) async throws {
        try #require(initialInventory != nil)
        try await scaffold(cli, app: id, port: port)
        try await preparePeer(cli)
        let original = try await deploy(cli, app: id, port: port, message: "hello-world")
        let peer = try await deploy(cli, app: control, port: controlPort, message: control)

        try await edit(cli, app: id, message: "edited-\(id)")
        let edited = try await deploy(cli, app: id, port: port, message: "edited-\(id)")
        try #require(original != edited, "Redeploy must replace the running project")
        try await requirePeer(cli, processID: peer)
    }

    private func preparePeer(_ cli: WendyE2ESession) async throws {
        try await scaffold(cli, app: control, port: controlPort)
        try await edit(cli, app: control, message: control)
    }

    func startPeer(_ cli: WendyE2ESession) async throws -> String {
        try #require(initialInventory != nil)
        try await preparePeer(cli)
        return try await deploy(cli, app: control, port: controlPort, message: control)
    }

    func createProjectDirectories(_ cli: WendyE2ESession) async throws {
        for directory in [id, control] {
            try await cli.sh("mkdir \(directory)")
            projectDirectories.append(directory)
        }
    }

    func requirePeer(_ cli: WendyE2ESession, processID: String) async throws {
        let before = try #require(initialInventory)
        try #require(try await process(cli, app: control, port: controlPort) == processID)
        try await response(cli, url: "http://127.0.0.1:\(controlPort)", message: control)
        let unrelated = try await inventory(cli).filter { $0.name != id && $0.name != control }
        try #require(unrelated == before)
    }

    func cleanUp(_ cli: WendyE2ESession) async throws {
        guard let before = initialInventory else { return }
        var failures: [String] = []
        for app in [id, control] {
            do {
                if try await inventory(cli).contains(where: { $0.name == app }) {
                    try await cli.sh(
                        "\(command) --json --device \(device) device apps remove \(app) --force --cleanup"
                    )
                }
            } catch {
                failures.append("Removing \(app) failed: \(error)")
            }
        }
        do { try await resources(cli, cleanup: true) } catch {
            failures.append("Resource cleanup failed: \(error)")
        }
        do {
            let remaining = try await inventory(cli)
            if remaining != before {
                failures.append("Expected original app inventory \(before), found \(remaining)")
            }
        } catch { failures.append("Reading final app inventory failed: \(error)") }

        for directory in projectDirectories {
            do {
                try await cli.sh(
                    "rm -rf -- \(directory) && test ! -e \(directory) && test ! -L \(directory)"
                )
            } catch { failures.append("Removing owned project \(directory): \(error)") }
        }

        // Record cleanup diagnostics even when scenario.run rethrows an earlier body error.
        try #require(failures.isEmpty, "\(failures.joined(separator: "\n"))")
    }

    private struct FixtureError: Error, CustomStringConvertible {
        let description: String
    }

    private nonisolated func scaffold(_ cli: WendyE2ESession, app: String, port: Int) async throws {
        try await cli.sh(
            "\(command) init \(app) --target wendyos --language python --template simple-api "
                + "--var APP_ID=\(app) --var PORT=\(port) --assistant skip --git-init no </dev/null"
        )
        let path = app + "/wendy.json"
        let manifest = try await FirstAppFixture.manifest(cli, path: path)
        try #require(
            manifest["appId"] as? String == app && manifest["platform"] as? String == "linux"
        )
        let readiness = try #require(manifest["readiness"] as? [String: Any])
        let tcp = try #require(readiness["tcpSocket"] as? [String: Int])
        try #require(tcp["port"] == port)
        let dockerfile = try await LocalCLIAssertions.read(cli, path: app + "/Dockerfile")
        try #require(
            dockerfile.contains("COPY app.py .")
                && dockerfile.contains(#"CMD ["python", "app.py"]"#)
        )
        try await FirstAppFixture.validate(cli, path: path)
        try await cli.sh("cd \(app) && sha256sum Dockerfile app.py wendy.json")
    }

    private func edit(_ cli: WendyE2ESession, app: String, message: String) async throws {
        let path = app + "/app.py"
        let source = try await LocalCLIAssertions.read(cli, path: path)
        let original = #"return {"message": "hello-world"}"#
        try #require(source.components(separatedBy: original).count == 2)
        try await LocalCLIAssertions.write(
            cli,
            path: path,
            text: source.replacingOccurrences(
                of: original,
                with: "return {\"message\": \"\(message)\"}"
            )
        )
    }

    private func deploy(
        _ cli: WendyE2ESession,
        app: String,
        port: Int,
        message: String
    ) async throws -> String {
        let (url, _) = try await runReady(cli, app: app, port: port)
        try await response(cli, url: url, message: message)
        let matches = try await inventory(cli).filter { $0.name == app }
        try #require(
            matches.count == 1 && matches[0].runningState == "RUNNING"
                && matches[0].version == "0.1.0"
        )
        return try await process(cli, app: app, port: port)
    }

    func readyCommand(_ app: String) -> String {
        "\(command) run --prefix \(app) --device \(device) --builder docker --skip-cloud-registration "
            + "--detach --wait-ready --no-restart --json </dev/null"
    }

    func runReady(
        _ cli: WendyE2ESession,
        app: String,
        port: Int,
        recordBuildFailureLog: Bool = false
    ) async throws -> (String, String) {
        let (outcome, log) = try await cli.sh(
            readyCommand(app)
        ) { result in
            if recordBuildFailureLog && result.status.isFailure {
                await Self.recordBuildFailureLog(cli, stderr: result.normalizedStderr)
            }
            try result.requireSuccess()
            let outcome = try JSONDecoder().decode(
                HTTPAppFixture.RunResult.self,
                from: Data(result.stdout.utf8)
            )
            return (outcome, result.stderr)
        }
        try #require(outcome.app == app && outcome.device == "127.0.0.1")
        try #require(outcome.status == "ready" && outcome.readiness == "passed")
        try await HTTPAppFixture.checkTCP(cli, .ready, host: "127.0.0.1", port: port)
        let url = try #require(outcome.url)
        let parts = try #require(URLComponents(string: url))
        let host = try #require(parts.host)
        try #require(parts.port == port && url == "http://\(host):\(port)")
        // The CLI can announce a guest interface IP for a loopback Agent connection.
        let addresses = try await cli.sh("ip -j address show") { result in
            try result.requireSuccess()
            return try JSONDecoder().decode([Interface].self, from: Data(result.stdout.utf8))
        }
        try #require(addresses.flatMap(\.addr_info).contains { $0.local == host })
        return (url, log)
    }

    private struct Interface: Decodable {
        let addr_info: [Address]
        struct Address: Decodable { let local: String }
    }

    private func response(_ cli: WendyE2ESession, url: String, message: String) async throws {
        let result = try await cli.sh(
            "curl --silent --show-error --fail --noproxy '*' --max-time 4 \(LocalCLIAssertions.quote(url))"
        ) { result in
            try result.requireSuccess()
            return try JSONDecoder().decode([String: String].self, from: Data(result.stdout.utf8))
        }
        try #require(result == ["message": message])
    }

    func process(_ cli: WendyE2ESession, app: String, port: Int) async throws -> String {
        // Bind the served payload to this exact containerd task and to the rendered source bytes.
        try await cli.sh(
            """
            set -eu
            pid=$(ctr -n default tasks ls | awk '$1 == "\(app)" && $3 == "RUNNING" {print $2}')
            test -n "$pid"
            ss -Hltpn 'sport = :\(port)' | grep -F "pid=$pid," >&2
            cmp \(app)/app.py "/proc/$pid/root/app/app.py"
            awk '{print $1, $22}' "/proc/$pid/stat"
            """
        ) { result in
            try result.requireSuccess()
            return result.normalizedStdout
        }
    }

    func inventory(_ cli: WendyE2ESession) async throws -> [HTTPAppFixture.App] {
        try await cli.sh("\(command) --json --device \(device) device apps list") { result in
            try result.requireSuccess()
            return try JSONDecoder().decode(
                [HTTPAppFixture.App].self,
                from: Data(result.stdout.utf8)
            )
            .sorted { $0.name < $1.name }
        }
    }

    private func resources(_ cli: WendyE2ESession, cleanup: Bool) async throws {
        let script = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
            .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
            .appendingPathComponent("Scripts/E2ESourceBuildResources.py")
        let variant: [String]
        switch project {
        case .pythonTemplate: variant = []
        case .serviceRecovery: variant = ["service-recovery"]
        default: variant = ["native-layers"]
        }
        let arguments =
            [script.path] + variant + [
                id, control, cleanup ? "cleanup" : "preflight", String(port),
                String(controlPort),
            ]
        try await cli.sh(
            "python3 " + arguments.map(LocalCLIAssertions.quote).joined(separator: " ")
        ) { result in
            guard result.status.isSuccess else {
                throw FixtureError(description: "\(result.status): \(result.readableStderr)")
            }
        }
    }
}
