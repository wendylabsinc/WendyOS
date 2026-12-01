import Foundation
import Testing
import WendyE2ETesting

@Suite
struct `'wendy device volumes remove'` {
    let scenario = CLIAndAgentScenario()

    /**
     Displays usage for `wendy device volumes remove`. The output includes the
     command synopsis, local flags, inherited global flags, and concise
     descriptions. Help exits successfully, writes to stdout, emits no
     stderr, and leaves configuration, cache, project, cloud, and device
     state untouched.
     */
    @Test
    func `prints command help`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await cli.sh("wendy device volumes remove --help") { result in
                #expect(result.status.isSuccess)
                #expect(result.stdout.contains("Remove a persistent volume"))
                #expect(result.stdout.contains("wendy device volumes remove [name] [flags]"))
                #expect(result.stdout.contains("--force"))
                #expect(result.stdout.contains("--device"))
                #expect(result.stderr == "")
            }
        }
    }

    /**
     `--device` selects the target device hostname and skips discovery and
     pickers.
     */
    @Test(
        .disabled(
            "WDY-1952: explicit-target removal needs seeded managed-agent persistent-volume state without a physical device."
        )
    )
    func `uses explicit device selection without prompting`() async throws {}

    /**
     Without an explicit or configured device in a non-interactive context,
     reports that a device selection is required, emits no prompt escape
     sequences, and performs no device operation.
     */
    @Test
    func `reports missing device selection in non-interactive mode`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await cli.sh("wendy device volumes remove example --force --json") { result in
                #expect(result.status.isFailure)
                #expect(result.stdout == "")
                #expect(result.stderr.contains("no device specified"))
                #expect(!result.stderr.contains("Select a device"))
            }
        }
    }

    /**
     Connection failures, timeouts, and incompatible agent responses produce
     stderr diagnostics and a failure status. Output does not claim that the
     operation succeeded.
     */
    @Test(
        .disabled(
            "WDY-1952: connection and incompatible-RPC failures need controllable seeded managed-agent responses."
        )
    )
    func `reports unreachable devices without partial success`() async throws {}

    /**
     Two apps mount the same named volume at different paths. Each writes a
     record the other can read. After both consumers stop and are removed,
     declining removal preserves both records. Confirming removes the volume.
     Deploying again creates an empty volume, while the private peer continues
     serving its original record from its original process.
     */
    @Test(.enabled(if: managedHTTPAppTestsEnabled))
    func `removes a shared volume after confirmation and preserves private app data`() async throws
    {
        let privateCleanup = HTTPAppFixture.DeferredVolumeCleanup()
        try await HTTPAppFixture.runDirect(managedAfter: { cli, _ in
            try await privateCleanup.run(cli)
        }) { cli, _ in
            try #require(cli.machine.os == .linux && !WendyE2EEnvironment.parallel)
            try await HTTPAppFixture.withPersistedDeployment(cli, deferredCleanup: privateCleanup) {
                peer in
                let original = try await peer.response(cli)
                let privateBytes = try await peer.writeFreshRecord(cli, process: original)
                let baseline = try await peer.inventory(cli)

                try await HTTPAppFixture.withPersistedDeployment(cli) { writer in
                    let volume = try #require(writer.volume)
                    let first = try await writer.response(cli)
                    let message = try await writer.writeFreshRecord(cli, process: first)
                    try #require(privateBytes != message)

                    let reply = try await exchange(
                        cli,
                        writer: writer,
                        first: first,
                        message: message
                    )
                    try #require(reply != message && reply != privateBytes)
                    try await peer.requireRecord(cli, process: original, bytes: privateBytes)
                    try await peer.requireRecord(cli, process: original, bytes: nil, slot: .reply)
                    try await writer.requireVolumeOwners(cli, owners: [writer.app])
                    try await stopAndRemove(writer, cli)

                    try await removeVolume(
                        cli,
                        writer: writer,
                        volume: volume,
                        baseline: baseline,
                        confirm: false
                    )
                    try await writer.requireVolumeOwners(cli, owners: [])
                    try await writer.deploy(cli)
                    let recovered = try await writer.response(cli)
                    try #require(recovered.instance != first.instance)
                    try await writer.requireRecord(cli, process: recovered, bytes: message)
                    try await writer.requireRecord(
                        cli,
                        process: recovered,
                        bytes: reply,
                        slot: .reply
                    )
                    try await writer.requireVolumeOwners(cli, owners: [writer.app])
                    try await stopAndRemove(writer, cli)

                    do {
                        try await removeVolume(
                            cli,
                            writer: writer,
                            volume: volume,
                            baseline: baseline,
                            confirm: true
                        )
                        let remaining = try await writer.volumes(cli)
                        try #require(!remaining.contains { $0.name == volume.name })
                    } catch {
                        await volume.retain("Confirmed removal was not verified: \(error)")
                        throw error
                    }
                    await volume.confirmedRemoval()
                    try await writer.deploy(cli)
                    let recreated = try await writer.response(cli)
                    try #require(
                        recreated.instance != recovered.instance
                            && recreated.instance != first.instance
                    )
                    try await writer.requireRecord(cli, process: recreated, bytes: nil)
                    try await writer.requireRecord(
                        cli,
                        process: recreated,
                        bytes: nil,
                        slot: .reply
                    )
                    try await writer.requireVolumeOwners(cli, owners: [writer.app])
                    try await peer.requireRecord(cli, process: original, bytes: privateBytes)
                    try await peer.requireVolumeOwners(cli, owners: [peer.app])
                }
            }
        }
    }

    private func exchange(
        _ cli: WendyE2ESession,
        writer: HTTPAppFixture,
        first: HTTPAppFixture.Response,
        message: Data
    ) async throws -> Data {
        try await HTTPAppFixture.withProject(
            cli: cli,
            imageMayBeImported: false,
            mode: .prebuiltCompose,
            sharingWith: writer
        ) { reader in
            try await reader.deploy(cli)
            let second = try await reader.response(cli)
            try #require(second.instance != first.instance)
            try await reader.requireVolumeOwners(cli, owners: [writer.app, reader.app])
            try await reader.requireRecord(cli, process: second, bytes: message)
            let reply = try await reader.writeFreshRecord(cli, process: second, slot: .reply)
            try await writer.requireRecord(cli, process: first, bytes: reply, slot: .reply)
            try await reader.requireVolumeOwners(cli, owners: [writer.app, reader.app])
            try await reader.stop(cli, expectedVersion: nil)
            return reply
        }
    }

    private func stopAndRemove(_ app: HTTPAppFixture, _ cli: WendyE2ESession) async throws {
        try await app.stop(cli, expectedVersion: nil)
        try await cli.sh("\(app.command) device apps remove '\(app.app)' --force")
    }

    private func removeVolume(
        _ cli: WendyE2ESession,
        writer: HTTPAppFixture,
        volume: HTTPAppFixture.VolumeCleanup,
        baseline: [HTTPAppFixture.App],
        confirm: Bool
    ) async throws {
        try await writer.requireRestoredApps(cli, baseline)
        try await writer.requireVolumeOwners(cli, owners: [])
        let root = try #require(cli.workingDirectory) + "/" + writer.app
        // A successful interactive command can offer to install shell completions before exiting.
        let config = URL(fileURLWithPath: try #require(cli.env["TMPDIR"]), isDirectory: true)
            .appendingPathComponent("volume-pty-" + UUID().uuidString, isDirectory: true)
        try FileManager.default.createDirectory(
            at: config,
            withIntermediateDirectories: false,
            attributes: [.posixPermissions: 0o700]
        )
        defer {
            do {
                try FileManager.default.removeItem(at: config)
            } catch {
                Issue.record("Could not remove volume PTY config at \(config.path): \(error)")
            }
        }
        try Data(#"{"completionPromptDismissed":true}"#.utf8)
            .write(to: config.appendingPathComponent("config.json"), options: .withoutOverwriting)
        let question = "Remove volume \"\(volume.name)\"? All data will be permanently deleted."
        _ = try await ProjectAuthoringFixture.terminal(
            cli,
            root: root,
            name: confirm ? "confirm" : "decline",
            workingDirectory: root,
            launcher: ["env", "WENDY_RUN_NO_CLOUD_FALLBACK=1", "WENDY_CONFIG_DIR=\(config.path)"],
            arguments: [
                "--json=false", "--device", writer.device, "device", "volumes", "remove",
                volume.name,
            ],
            steps: [
                .init(question, send: confirm ? "y" : "n"),
                .init(confirm ? "Volume \"\(volume.name)\" removed." : "Cancelled."),
            ]
        )
    }

    /**
     Prompts for a volume when its name is omitted in an interactive session.

     The selected volume is passed to the removal flow; cancellation leaves
     device storage unchanged.
     */
    @Test(
        .disabled(
            "WDY-1952: omitted names intentionally open a device-backed volume picker and need seeded list results."
        )
    )
    func `selects a missing volume name interactively`() async throws {}

    /**
     An unknown volume name fails without deleting similarly named volumes or
     application containers.
     */
    @Test(
        .disabled(
            "WDY-1952: unknown-volume isolation needs seeded neighboring volume and application state."
        )
    )
    func `reports unknown volumes without deleting data`() async throws {}

    /**
     Rejects flags that are not part of the command's documented interface.

     The command reports a usage error on stderr and does not perform the
     requested operation.
     */
    @Test
    func `rejects undocumented flags`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await cli.sh("wendy device volumes remove example --bogus") { result in
                #expect(result.status.isFailure)
                #expect(result.stdout == "")
                #expect(result.stderr.contains("unknown flag"))
            }
        }
    }

    /**
     Rejects more positional arguments than the command's documented interface
     accepts.

     Validation fails before the requested cloud or device operation begins.
     */
    @Test
    func `rejects extra positional arguments`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await cli.sh("wendy device volumes remove one two") { result in
                #expect(result.status.isFailure)
                #expect(result.stdout == "")
                #expect(result.stderr.contains("accepts at most 1 arg(s), received 2"))
            }
        }
    }
}
