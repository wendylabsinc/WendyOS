import Foundation
import Testing
import WendyE2ETesting

actor LegacyResourceFixture {
    private let name: String
    private let script: String
    private let app = "e2e-res-" + UUID().uuidString.lowercased()

    private struct App: Decodable {
        struct Service: Decodable {
            let name: String
            let runningState: String
        }
        let name: String
        let runningState: String
        let terminationReason: String?
        let exitCode: Int?
        let services: [Service]?

        var identities: [String] {
            [name] + (services ?? []).map { name + "/" + $0.name }
        }
    }

    private var initialInventory: [String]?

    init(name: String, script: String) {
        self.name = name
        self.script = script
    }

    func prepare(_ cli: WendyE2ESession, agent: WendyE2ESession) async throws {
        try #require((ProcessInfo.processInfo.environment["WENDY_AGENT_SOCKET"] ?? "").isEmpty)
        if managedHTTPAppTestsEnabled || agent.machine.address == HTTPAppFixture.managedSelector {
            try #require(managedHTTPAppTestsEnabled, "Enable the managed fixture for loopback")
            try #require(
                cli.machine.os == .linux && agent.machine.os == .linux
                    && !WendyE2EEnvironment.parallel
            )
            let verify = try HTTPAppFixture.managedAgentVerification()
            try await verify(cli, agent)
            try await cli.sh(#"test ! -e "$WENDY_CONFIG_DIR/config.json""#)
        }
        let before = try await inventory(cli, agent: agent)
        try #require(!before.contains { $0.name == app })
        _ = try await helper(cli, agent: agent, action: "prepare")
        initialInventory = before.flatMap(\.identities).sorted()
    }

    func runAttached(_ cli: WendyE2ESession, agent: WendyE2ESession) async throws -> [String] {
        let run = try await helper(cli, agent: agent, action: "run")
        let output = run.normalizedStdout + "\n" + run.normalizedStderr
        try #require(
            !output.localizedCaseInsensitiveContains("FAIL")
                && !output.contains("Traceback (most recent call last)")
                && !output.contains("Warning: service db stream:")
                && !output.contains("Warning: service api stream:")
                && !output.contains("Notice: native application logs unavailable")
        )
        // The Agent may publish the recorded exit just after closing the attached stream.
        // Group inventory exposes each service's state, but no per-service exit code.
        let multi = name == "python-multiservice-resources"
        var observed: App?
        for attempt in 1...6 {
            observed = try await inventory(cli, agent: agent).first { $0.name == app }
            if let observed, observed.runningState == "STOPPED", multi || observed.exitCode != nil {
                break
            }
            if attempt < 6 { try await Task.sleep(for: .seconds(1)) }
        }
        let item = try #require(observed, "Expected the uniquely named app in inventory")
        try #require(item.runningState == "STOPPED")
        if let code = item.exitCode { try #require(code == 0) }
        if multi {
            let services = try #require(item.services)
            try #require(services.count == 2 && Set(services.map(\.name)) == ["api", "db"])
            try #require(services.allSatisfy { $0.runningState == "STOPPED" })
            if managedHTTPAppTestsEnabled {
                _ = try await helper(cli, agent: agent, action: "service-exits")
            }
        } else {
            try #require(item.exitCode == 0 && item.terminationReason == "exited")
        }
        return run.normalizedStdout.components(separatedBy: "\n")
    }

    func cleanUp(_ cli: WendyE2ESession, agent: WendyE2ESession) async throws {
        // An unarmed hook can follow a refused target, an inventory error or a collision.
        guard let initialInventory else { return }
        var failures: [String] = []
        do {
            if try await inventory(cli, agent: agent).contains(where: { $0.name == app }) {
                _ = try await wendy(
                    cli,
                    agent: agent,
                    ["device", "apps", "remove", app, "--force", "--cleanup"]
                )
            }
        } catch { failures.append("Removing \(app): \(error)") }
        do { _ = try await helper(cli, agent: agent, action: "cleanup") } catch {
            failures.append("Cleaning \(app) fixture resources: \(error)")
        }
        do {
            let after = try await inventory(cli, agent: agent).flatMap(\.identities).sorted()
            if after != initialInventory {
                failures.append("Expected \(initialInventory), found \(after)")
            }
        } catch { failures.append("Reading final app inventory: \(error)") }
        // Record even when the scenario rethrows an earlier setup or payload failure.
        try #require(failures.isEmpty, "\(failures.joined(separator: "\n"))")
    }

    private func inventory(
        _ cli: WendyE2ESession,
        agent: WendyE2ESession
    ) async throws -> [App] {
        let result = try await wendy(cli, agent: agent, ["device", "apps", "list"])
        return try JSONDecoder().decode([App].self, from: Data(result.stdout.utf8))
    }

    private func wendy(
        _ cli: WendyE2ESession,
        agent: WendyE2ESession,
        _ args: [String]
    ) async throws -> WendyE2EShellResult {
        let arguments = ["--json", "--device", agent.machine.address] + args
        let posix = arguments.map(LocalCLIAssertions.quote).joined(separator: " ")
        let power = arguments.map(LocalCLIAssertions.powerQuote).joined(separator: " ")
        return try await cli.sh(
            posix: "env WENDY_RUN_NO_CLOUD_FALLBACK=1 wendy \(posix)",
            power: "$env:WENDY_RUN_NO_CLOUD_FALLBACK='1'; wendy \(power); exit $LASTEXITCODE"
        ) { result in
            try result.requireSuccess()
            return result
        }
    }

    private func helper(
        _ cli: WendyE2ESession,
        agent: WendyE2ESession,
        action: String
    ) async throws -> WendyE2EShellResult {
        let args =
            [script, action, name, app, agent.machine.address]
            + (managedHTTPAppTestsEnabled ? ["--managed"] : [])
        return try await cli.sh(
            posix: "python3 -I " + args.map(LocalCLIAssertions.quote).joined(separator: " "),
            power: "python -I " + args.map(LocalCLIAssertions.powerQuote).joined(separator: " ")
                + "; exit $LASTEXITCODE"
        ) { result in
            try result.requireSuccess()
            return result
        }
    }
}
