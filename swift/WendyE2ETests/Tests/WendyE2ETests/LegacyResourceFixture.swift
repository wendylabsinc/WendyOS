import Foundation
import Testing
import WendyE2ETesting

actor LegacyResourceFixture {
    private let name: String
    private let root: String
    #if os(macOS) || os(Linux)
        private var local: LocalResourceProject?
        private var acquired = false
    #endif
    private var remote: RemoteResourceFiles?
    private var selectedAddresses: String?
    private var incompleteRemoteAction: String?
    private var attachedRecovery: (command: String, marker: String, nonce: String)?
    private let tool: String
    private let app = "e2e-res-" + UUID().uuidString.lowercased()

    struct App: Decodable {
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

    private let owner = UUID().uuidString.lowercased().replacingOccurrences(of: "-", with: "")
    private var deploymentAttempted = false
    private var initialInventory: [String]?

    init(name: String, root: String, tool: String) {
        self.name = name
        self.root = root
        self.tool = tool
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
        if !managedHTTPAppTestsEnabled {
            remote = try await RemoteResourceFiles.provisioned(cli)
        }
        #if os(macOS) || os(Linux)
            if cli.machine.isLocal, cli.machine.os == .current {
                local = try LocalResourceProject(
                    cli,
                    name: name,
                    app: app,
                    owner: owner,
                    selector: agent.machine.address,
                    root: root,
                    managed: managedHTTPAppTestsEnabled
                )
            } else {
                _ = try await helper(cli, agent: agent, action: "target")
            }
        #else
            _ = try await helper(cli, agent: agent, action: "target")
        #endif
        let before = try await inventory(cli, agent: agent)
        try #require(!before.contains { $0.name == app })
        initialInventory = before.flatMap(\.identities).sorted()
        #if os(macOS) || os(Linux)
            if let local {
                try local.claim(cli)
                acquired = true
                try await local.prepare(cli)
                return
            }
        #endif
        _ = try await helper(cli, agent: agent, action: "prepare")
    }

    func runAttached(_ cli: WendyE2ESession, agent: WendyE2ESession) async throws -> [String] {
        deploymentAttempted = true
        let run: WendyE2EShellResult
        #if os(macOS) || os(Linux)
            if let local {
                run = try await local.run(cli)
            } else {
                run = try await helper(cli, agent: agent, action: "run")
            }
        #else
            run = try await helper(cli, agent: agent, action: "run")
        #endif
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
                try #require(try await owned(cli, agent: agent))
                try await LegacyServiceExits.requireClean(cli, app: app)
            }
        } else {
            try #require(item.exitCode == 0 && item.terminationReason == "exited")
        }
        return run.normalizedStdout.components(separatedBy: "\n")
    }

    func cleanUp(_ cli: WendyE2ESession, agent: WendyE2ESession) async throws {
        if Task.isCancelled && remote?.supportsAttached == true {
            try await Task { try await finishCleanup(cli, agent: agent) }.value
        } else {
            try await finishCleanup(cli, agent: agent)
        }
    }

    private func finishCleanup(_ cli: WendyE2ESession, agent: WendyE2ESession) async throws {
        guard let initialInventory else { return }
        if let recovery = attachedRecovery, let remote, incompleteRemoteAction == "run" {
            // The test task or its original SSH transport may already be cancelled.
            // A new connection can authorize cleanup, but can never turn that failure into a pass.
            let proof = try await remote.invoke(
                cli,
                command: recovery.command,
                marker: recovery.marker
            )
            guard RemoteResourceFiles.completed(proof, marker: recovery.marker),
                proof.status.isSuccess,
                proof.normalizedStderr.hasSuffix(
                    "\nrun-\(recovery.nonce)=drained\n\n\(recovery.marker)=0\n"
                )
            else {
                throw AppTerminalError("Cannot prove the original attached resource group drained")
            }
            incompleteRemoteAction = nil
            attachedRecovery = nil
        }
        if let action = incompleteRemoteAction {
            let error = AppTerminalError(
                "Missing complete CLI-host reply for \(action); retaining owned resource project \(app)"
            )
            Issue.record("\(error)")
            throw error
        }
        do {
            if managedHTTPAppTestsEnabled {
                let verify = try HTTPAppFixture.managedAgentVerification()
                try await verify(cli, agent)
            }
            let authorized = try await owned(cli, agent: agent)
            if !deploymentAttempted && !authorized { return }
            try #require(authorized, "Missing fixture ownership receipt")
            if !deploymentAttempted {
                try await release(cli, agent: agent)
                return
            }
        } catch {
            Issue.record("Could not establish cleanup ownership for \(app): \(error)")
            throw error
        }
        var failures: [String] = []
        do {
            if try await inventory(cli, agent: agent).contains(where: { $0.name == app }) {
                #if os(macOS) || os(Linux)
                    if let local {
                        try await local.remove(cli)
                    } else {
                        _ = try await helper(cli, agent: agent, action: "remove")
                    }
                #else
                    _ = try await helper(cli, agent: agent, action: "remove")
                #endif
            }
        } catch { failures.append("Removing \(app): \(error)") }
        do {
            #if os(macOS) || os(Linux)
                if let local {
                    try await local.cleanUp(cli)
                } else {
                    _ = try await helper(cli, agent: agent, action: "cleanup")
                }
            #else
                _ = try await helper(cli, agent: agent, action: "cleanup")
            #endif
        } catch {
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
        do { try await release(cli, agent: agent) } catch {
            Issue.record("Releasing \(app) fixture directory failed: \(error)")
            throw error
        }
    }

    private func owned(_ cli: WendyE2ESession, agent: WendyE2ESession) async throws -> Bool {
        #if os(macOS) || os(Linux)
            if let local { return try acquired && local.owned(cli) }
        #endif
        let result = try await helper(cli, agent: agent, action: "authorize")
        let answer = result.normalizedStdout.trimmingCharacters(in: .newlines)
        try #require(["owned", "unclaimed"].contains(answer))
        return answer == "owned"
    }

    private func release(_ cli: WendyE2ESession, agent: WendyE2ESession) async throws {
        #if os(macOS) || os(Linux)
            if let local {
                try local.release(cli)
                return
            }
        #endif
        _ = try await helper(cli, agent: agent, action: "release")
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

    private func runRemoteAttached(
        _ cli: WendyE2ESession,
        remote: RemoteResourceFiles,
        selector: String,
        addresses: String
    ) async throws -> WendyE2EShellResult {
        let nonce = UUID().uuidString.lowercased()
        let base = ["attached", name, app, selector, owner, root, addresses]
        func command(_ step: String, _ binding: [String] = []) -> String {
            remote.tool + " _resource-files "
                + (base + [step, nonce] + binding)
                .map(LocalCLIAssertions.quote).joined(separator: " ")
        }
        let marker = "attached-" + nonce
        incompleteRemoteAction = "run"
        let acquired = try await remote.invoke(cli, command: command("acquire"), marker: marker)
        let identity = acquired.normalizedStdout.trimmingCharacters(in: .newlines)
        let parts = identity.split(separator: ":", omittingEmptySubsequences: false)
        guard RemoteResourceFiles.completed(acquired, marker: marker), acquired.status.isSuccess,
            parts.count == 2, parts.allSatisfy({ UInt64($0) != nil }),
            acquired.normalizedStdout == identity + "\n"
        else { throw AppTerminalError("Incomplete attached resource acquisition") }

        let dispatch = command("launch", [identity])
        async let launched = remote.invoke(cli, command: dispatch, marker: marker)
        let started = try await remote.invoke(
            cli,
            command: command("started", [identity]),
            marker: marker
        )
        let fields = started.normalizedStdout.trimmingCharacters(in: .newlines).split(
            separator: ":"
        )
        guard RemoteResourceFiles.completed(started, marker: marker), started.status.isSuccess,
            fields.count == 2, ["live", "ended"].contains(String(fields[0])),
            let pid = Int32(fields[1]), pid > 1, started.normalizedStdout == "\(fields[0]):\(pid)\n"
        else { throw AppTerminalError("Incomplete attached resource start") }
        let binding = [identity, String(pid)]
        let recovery = (command("recover", binding), marker, nonce)
        if fields[0] == "live" { attachedRecovery = recovery }
        let launch = try await launched
        try Task.checkCancellation()
        guard RemoteResourceFiles.completed(launch, marker: marker), launch.status.isSuccess else {
            throw AppTerminalError(
                "Lost attached resource transport or supervisor failure: \(launch.readableStderr)"
            )
        }
        attachedRecovery = recovery
        let result = try await remote.invoke(
            cli,
            command: command("collect", binding),
            marker: marker
        )
        guard RemoteResourceFiles.completed(result, marker: marker),
            result.normalizedStderr.hasSuffix(
                "\nrun-\(nonce)=drained\n\n\(marker)=\(result.status.exitCode ?? -1)\n"
            )
        else { throw AppTerminalError("Missing authenticated attached workload completion") }
        incompleteRemoteAction = nil
        attachedRecovery = nil
        try result.requireSuccess()
        return result
    }

    private func helper(
        _ cli: WendyE2ESession,
        agent: WendyE2ESession,
        action: String
    ) async throws -> WendyE2EShellResult {
        guard !managedHTTPAppTestsEnabled else {
            throw AppTerminalError("Expected the native managed resource workflow")
        }
        let args = [
            "_resource-fixture", action, name, app, agent.machine.address,
            "--owner", owner, "--repository", root,
        ]
        if let remote {
            guard incompleteRemoteAction == nil else {
                throw AppTerminalError(
                    "Earlier CLI-host resource operation has an incomplete reply"
                )
            }
            if action == "run", remote.supportsAttached {
                guard let selectedAddresses else {
                    throw AppTerminalError("Missing selected resource addresses")
                }
                return try await runRemoteAttached(
                    cli,
                    remote: remote,
                    selector: agent.machine.address,
                    addresses: selectedAddresses
                )
            }
            let nonce = UUID().uuidString.lowercased()
            let nativeRemove = action == "remove" && remote.supportsRemoval
            let isLiveAction = action == "run" || action == "remove"
            let command: String
            if isLiveAction && !nativeRemove {
                command =
                    LocalCLIAssertions.quote(tool) + " "
                    + args.map(LocalCLIAssertions.quote).joined(separator: " ")
            } else {
                var inputs = [action, name, app, agent.machine.address, owner, root]
                if action != "target" {
                    guard let selectedAddresses else {
                        throw AppTerminalError("Missing selected resource addresses")
                    }
                    inputs.append(selectedAddresses)
                }
                if nativeRemove { inputs.append(nonce) }
                command =
                    remote.tool + " _resource-files "
                    + inputs.map(LocalCLIAssertions.quote).joined(separator: " ")
            }
            let marker = "resource-" + nonce
            incompleteRemoteAction = action
            let result = try await remote.invoke(cli, command: command, marker: marker)
            guard RemoteResourceFiles.completed(result, marker: marker) else {
                throw AppTerminalError("Incomplete CLI-host resource reply for \(action)")
            }
            if nativeRemove
                && !result.normalizedStderr.hasSuffix(
                    "\nresource-remove-\(nonce)=complete\n\n\(marker)=\(result.status.exitCode ?? -1)\n"
                )
            {
                throw AppTerminalError(
                    "Missing target removal completion for \(app): \(result.readableStderr)"
                )
            }
            if result.status.isSuccess && action == "target" {
                let addresses = try JSONDecoder().decode(
                    [String].self,
                    from: Data(result.stdout.utf8)
                )
                let pin = String(decoding: try JSONEncoder().encode(addresses), as: UTF8.self)
                guard !addresses.isEmpty, addresses.allSatisfy({ !$0.isEmpty }),
                    addresses == Set(addresses).sorted(), result.normalizedStdout == pin + "\n"
                else { throw AppTerminalError("Missing or invalid addresses from CLI host") }
                selectedAddresses = pin
            } else if result.status.isSuccess && !isLiveAction {
                let answers: [String: [String]] = [
                    "prepare": ["prepared"],
                    "authorize": ["owned", "unclaimed"],
                    "cleanup": ["clean"], "release": ["released"],
                ]
                guard
                    answers[action]?.contains(where: { result.normalizedStdout == $0 + "\n" })
                        == true
                else {
                    throw AppTerminalError("Unexpected CLI-host resource reply for \(action)")
                }
            }
            incompleteRemoteAction = nil
            try result.requireSuccess()
            return result
        }
        return try await cli.sh(
            posix: LocalCLIAssertions.quote(tool) + " "
                + args.map(LocalCLIAssertions.quote).joined(separator: " "),
            power: "& " + LocalCLIAssertions.powerQuote(tool) + " "
                + args.map(LocalCLIAssertions.powerQuote).joined(separator: " ")
                + "; exit $LASTEXITCODE"
        ) { result in
            try result.requireSuccess()
            return result
        }
    }
}
