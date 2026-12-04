import Foundation
import Testing
import WendyE2ETesting

private let authModesOwnedAgentEnabled: Bool = {
    #if os(Linux)
        WendyE2EMachine.cli.isLocal && WendyE2EMachine.agent.isLocal
            && ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_DISPOSABLE_AGENT"]
                == "true"
    #else
        false
    #endif
}()

@Suite(
    .serialized,
    .enabled(if: authModesOwnedAgentEnabled, "Requires the explicitly disposable local Linux guest")
)
struct AuthModesLocalRoleTests {
    /** Coarse local roles through ordinary public CLI commands, not Cloud rights.
     Only the owned Agent is closed. Its process and private state are disposed;
     no in-place Open transition is attempted or credited. */
    @Test(.timeLimit(.minutes(5)))
    func `A03 A06 A07 A08 A18 local roles keyless and owner handoff stay Closed`() async throws {
        #if os(Linux)
            let artifacts = URL(
                fileURLWithPath: try WendyE2ERecorder(
                    filePath: #filePath,
                    function: #function,
                    line: #line
                ).testDirectoryPath
            )
            try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
                let agent = try AuthModesOwnedAgent(cli: cli, artifacts: artifacts)
                try await agent.withCleanup { agent in
                    let owner = try await AuthModesComputer.create(
                        cli: cli,
                        root: agent.root,
                        name: "owner",
                        address: agent.address
                    )
                    let viewer = try await AuthModesComputer.create(
                        cli: cli,
                        root: agent.root,
                        name: "viewer",
                        address: agent.address
                    )
                    let operatorKey = try await AuthModesComputer.create(
                        cli: cli,
                        root: agent.root,
                        name: "operator",
                        address: agent.address
                    )
                    let other = try await AuthModesComputer.create(
                        cli: cli,
                        root: agent.root,
                        name: "other-owner",
                        address: agent.address
                    )
                    let stranger = try await AuthModesComputer.create(
                        cli: cli,
                        root: agent.root,
                        name: "stranger",
                        address: agent.address
                    )
                    try await agent.start()
                    try await owner.access(shape: "open", display: true)
                    let state = agent.config.appendingPathComponent("trusted-keys.json")
                    #expect(!FileManager.default.fileExists(atPath: state.path))
                    _ = try await owner.refused(
                        ["device", "keys", "list"],
                        diagnostic: "close it first"
                    )
                    _ = try await owner.refused(
                        ["device", "access", "keyless", "on"],
                        diagnostic: "close it first"
                    )
                    _ = try await owner.refused(
                        ["device", "access", "close"],
                        diagnostic: "pass --yes"
                    )
                    #expect(!FileManager.default.fileExists(atPath: state.path))
                    struct Closed: Decodable {
                        let shape: String
                        let owner: AuthModesComputer.Key
                    }
                    let closed = try await owner.success(["device", "access", "close", "--yes"])
                    let acknowledgement = try JSONDecoder().decode(
                        Closed.self,
                        from: closed.stdoutBytes
                    )
                    #expect(
                        acknowledgement.shape == "closed"
                            && acknowledgement.owner.fingerprint == owner.identity.fingerprint
                    )
                    try await agent.restartAfterMutation()
                    try await owner.access(shape: "closed", role: "owner", display: true)
                    let attributes = try FileManager.default.attributesOfItem(atPath: state.path)
                    #expect((attributes[.posixPermissions] as? NSNumber)?.intValue == 0o600)
                    let firstInventory = try await owner.keys()
                    #expect(
                        firstInventory.count == 1
                            && firstInventory[0].fingerprint == owner.identity.fingerprint
                            && firstInventory[0].role == "owner"
                    )
                    let humanInventory = try await owner.success(
                        ["device", "keys", "list"],
                        json: false
                    )
                    #expect(humanInventory.stdout.contains(owner.identity.fingerprint))
                    let onlyOwner = try Data(contentsOf: state)
                    _ = try await owner.refused(
                        ["device", "keys", "remove", owner.identity.fingerprint, "--yes"],
                        diagnostic: "last owner"
                    )
                    _ = try await owner.refused(
                        ["device", "access", "close", "--yes"],
                        diagnostic: "already closed"
                    )
                    let initialStrangerRefusal = try await stranger.refused(
                        ["device", "access"],
                        diagnostic: "does not trust this computer's key"
                    )
                    let namesStranger = WendyE2EShellResult.readableErrorText(
                        initialStrangerRefusal.stderr
                    )
                    .contains(stranger.identity.fingerprint)
                    #expect(namesStranger)
                    let onlyOwnerUnchanged = try Data(contentsOf: state) == onlyOwner
                    #expect(onlyOwnerUnchanged)

                    for (computer, role) in [
                        (viewer, "viewer"), (operatorKey, "operator"), (other, "owner"),
                    ] {
                        let output = try await owner.success([
                            "device", "keys", "add", computer.publicExport.path, "--role", role,
                            "--label", computer.name,
                        ])
                        let added = try JSONDecoder().decode(
                            AuthModesComputer.Key.self,
                            from: output.stdoutBytes
                        )
                        #expect(
                            added.fingerprint == computer.identity.fingerprint && added.role == role
                                && added.addedBy == owner.identity.fingerprint
                        )
                        try await computer.access(shape: "closed", role: role, display: true)
                    }
                    let listed = try await owner.keys()
                    let labelBytes = Array(
                        (ProcessInfo.processInfo.hostName + "/" + NSUserName()).utf8.prefix(128)
                    )
                    var label = labelBytes
                    while String(validating: label, as: UTF8.self) == nil { label.removeLast() }
                    let expected: [String: (String, String, String, Bool)] = [
                        owner.identity.fingerprint: (
                            "owner", String(decoding: label, as: UTF8.self), "", true
                        ),
                        viewer.identity.fingerprint: (
                            "viewer", viewer.name, owner.identity.fingerprint, false
                        ),
                        operatorKey.identity.fingerprint: (
                            "operator", operatorKey.name, owner.identity.fingerprint, false
                        ),
                        other.identity.fingerprint: (
                            "owner", other.name, owner.identity.fingerprint, false
                        ),
                    ]
                    #expect(
                        listed.count == 4 && Set(listed.map(\.fingerprint)) == Set(expected.keys)
                    )
                    for row in listed {
                        let wanted = try #require(expected[row.fingerprint])
                        #expect(
                            row.role == wanted.0 && (row.label ?? "") == wanted.1
                                && (row.addedBy ?? "") == wanted.2
                                && (row.thisComputer ?? false) == wanted.3
                        )
                    }
                    struct BuildHost: Decodable {
                        let builder_enabled: Bool
                        let buildkit_available: Bool
                    }
                    func builderStatus() async throws -> BuildHost {
                        let result = try await owner.success(["device", "build-host", "status"])
                        return try JSONDecoder().decode(BuildHost.self, from: result.stdoutBytes)
                    }
                    let capabilities = try await builderStatus()
                    let marker = agent.config.appendingPathComponent("build-host-enabled")
                    #expect(
                        !capabilities.builder_enabled
                            && !FileManager.default.fileExists(atPath: marker.path)
                    )
                    var enabledNotice =
                        "Build host enabled. Target it with wendy run --build-host <device>.\n"
                    if !capabilities.buildkit_available {
                        enabledNotice +=
                            "Note: This device has no BuildKit daemon yet, so builds sent here will be refused.\n"
                            + "      Install buildkitd and start it on unix:///run/buildkit/buildkitd.sock before targeting this host.\n"
                    }
                    _ = try await owner.success(
                        ["device", "build-host", "enable"],
                        json: false,
                        stderr: enabledNotice
                    )
                    let markerMode =
                        try FileManager.default.attributesOfItem(atPath: marker.path)[
                            .posixPermissions
                        ] as? NSNumber
                    #expect(markerMode?.intValue == 0o600)
                    #expect(try await builderStatus().builder_enabled)
                    _ = try await operatorKey.refused(
                        ["device", "build-host", "disable"],
                        diagnostic: "owner role"
                    )
                    // Observe the enabled state and exact marker immediately after
                    // refusal, before the owner's normal disable can change it.
                    let retainedMode =
                        try FileManager.default.attributesOfItem(atPath: marker.path)[
                            .posixPermissions
                        ] as? NSNumber
                    #expect(retainedMode?.intValue == 0o600)
                    #expect(try await builderStatus().builder_enabled)
                    _ = try await owner.success(
                        ["device", "build-host", "disable"],
                        json: false,
                        stderr: "Build host disabled. This device will refuse remote builds.\n"
                    )
                    #expect(try await !builderStatus().builder_enabled)
                    #expect(!FileManager.default.fileExists(atPath: marker.path))

                    let beforeRefusals = try Data(contentsOf: state)
                    _ = try await owner.refused(
                        [
                            "device", "keys", "add", operatorKey.publicExport.path, "--role",
                            "viewer",
                        ],
                        diagnostic: "already trusted"
                    )
                    try await operatorKey.access(shape: "closed", role: "operator", display: true)
                    for computer in [viewer, operatorKey] {
                        _ = try await computer.refused(
                            ["device", "keys", "list"],
                            diagnostic: "owner role"
                        )
                        _ = try await computer.refused(
                            ["device", "access", "keyless", "on"],
                            diagnostic: "owner role"
                        )
                    }
                    let refusalsUnchanged = try Data(contentsOf: state) == beforeRefusals
                    #expect(refusalsUnchanged)
                    let replay = try await viewer.success(
                        ["device", "logs", "--no-follow", "--tail", "100"],
                        json: false,
                        stderr: "Requesting up to 100 recent log batches from the device.\n"
                    )
                    let freshViewerEvent = replay.stdout.split(whereSeparator: \.isNewline).contains
                    {
                        $0.contains(viewer.identity.fingerprint)
                            && $0.contains("key added as viewer")
                    }
                    #expect(freshViewerEvent, "Viewer must read its own fresh key-add event")

                    let beforeKeylessKeys = try await owner.keys()
                    let beforeKeylessStore = try Data(contentsOf: state)
                    func expectOnlyKeylessChange(_ enabled: Bool) throws {
                        guard
                            var expected = try AuthModesJSON.object(
                                String(decoding: beforeKeylessStore, as: UTF8.self)
                            ) as? [String: Any]
                        else { throw AuthModesJSON.Failure.invalidJSON }
                        expected["keyless_apps"] = enabled
                        let actual = try AuthModesJSON.object(
                            String(decoding: Data(contentsOf: state), as: UTF8.self)
                        )
                        let expectedBytes = try JSONSerialization.data(
                            withJSONObject: expected,
                            options: [.sortedKeys]
                        )
                        let actualBytes = try JSONSerialization.data(
                            withJSONObject: actual,
                            options: [.sortedKeys]
                        )
                        let onlyFlagChanged = expectedBytes == actualBytes
                        #expect(onlyFlagChanged, "Only the requested keyless flag may change")
                    }
                    for enabled in [true, false] {
                        let changed = try await owner.success([
                            "device", "access", "keyless", enabled ? "on" : "off",
                        ])
                        struct Keyless: Decodable { let keylessApps: Bool }
                        #expect(
                            try JSONDecoder().decode(Keyless.self, from: changed.stdoutBytes)
                                .keylessApps == enabled
                        )
                        try await agent.restartAfterMutation()
                        for (computer, role) in [
                            (owner, "owner"), (viewer, "viewer"), (operatorKey, "operator"),
                            (other, "owner"),
                        ] {
                            try await computer.access(shape: "closed", role: role, keyless: enabled)
                        }
                        #expect(try await owner.keys() == beforeKeylessKeys)
                        try expectOnlyKeylessChange(enabled)
                        if enabled {
                            try await stranger.access(shape: "closed", keyless: true, display: true)
                            _ = try await stranger.refused(
                                ["device", "keys", "list"],
                                diagnostic: "owner"
                            )
                        } else {
                            _ = try await stranger.refused(
                                ["device", "access"],
                                diagnostic: "does not trust this computer's key"
                            )
                            try await AuthModesReadiness.wait(for: stranger, allowed: false) {
                                try await agent.requireRunning()
                            }
                        }
                        // The normal human receipt is independent of the JSON
                        // acknowledgment above. Repeating the owner's setting
                        // uses the same documented Agent restart lifecycle.
                        let receipt = try await owner.success(
                            ["device", "access", "keyless", enabled ? "on" : "off"],
                            json: false
                        )
                        #expect(
                            receipt.stdout.contains(
                                enabled ? "Keyless apps on" : "Keyless apps off"
                            )
                        )
                        try await agent.restartAfterMutation()
                        #expect(try await owner.keys() == beforeKeylessKeys)
                        try expectOnlyKeylessChange(enabled)
                        for (computer, role) in [
                            (owner, "owner"), (viewer, "viewer"), (operatorKey, "operator"),
                            (other, "owner"),
                        ] {
                            try await computer.access(shape: "closed", role: role, keyless: enabled)
                        }
                    }
                    try await agent.finish()
                    try await agent.start()
                    try await owner.access(shape: "closed", role: "owner", display: true)
                    #expect(try await owner.keys() == beforeKeylessKeys)
                    try expectOnlyKeylessChange(false)
                    _ = try await owner.success([
                        "device", "keys", "remove", operatorKey.identity.fingerprint, "--yes",
                    ])
                    try await agent.restartAfterMutation()
                    let beforeTypo = try await owner.keys().sorted {
                        $0.fingerprint < $1.fingerprint
                    }
                    let missing = agent.root.appendingPathComponent(
                        "received-public-key-missing.txt"
                    )
                    #expect(!FileManager.default.fileExists(atPath: missing.path))
                    let beforeTypoState = try Data(contentsOf: state)
                    let typo = try await owner.refused(
                        [
                            "device", "keys", "add", missing.path, "--role", "viewer",
                        ],
                        diagnostic: "reading public key"
                    )
                    let typoDiagnostic = try AuthModesReadiness.diagnostic(in: typo.stderr)
                    #expect(
                        typoDiagnostic.message
                            == "reading public key: open \(missing.path): no such file or directory"
                    )
                    let typoStateUnchanged = try Data(contentsOf: state) == beforeTypoState
                    #expect(typoStateUnchanged)
                    let afterTypo = try await owner.keys().sorted {
                        $0.fingerprint < $1.fingerprint
                    }
                    #expect(afterTypo == beforeTypo)
                    // Retry a teammate's legitimate export with a changed role.
                    let imported = try await owner.addFromStdin(
                        operatorKey,
                        role: "viewer",
                        label: "changed-role"
                    )
                    #expect(
                        imported.fingerprint == operatorKey.identity.fingerprint
                            && imported.role == "viewer"
                    )
                    try await operatorKey.access(shape: "closed", role: "viewer", display: true)
                    let beforeUnknownRemoval = try Data(contentsOf: state)
                    let beforeUnknownKeys = try await owner.keys()
                    _ = try await owner.refused(
                        [
                            "device", "keys", "remove",
                            "sha256:" + String(repeating: "0", count: 64), "--yes",
                        ],
                        diagnostic: "no trusted key"
                    )
                    let unknownRemovalUnchanged =
                        try Data(contentsOf: state) == beforeUnknownRemoval
                    #expect(unknownRemovalUnchanged)
                    #expect(try await owner.keys() == beforeUnknownKeys)
                    let removed = try await other.success([
                        "device", "keys", "remove", owner.identity.fingerprint, "--yes",
                    ])
                    struct Removal: Decodable { let removed: String }
                    #expect(
                        try JSONDecoder().decode(Removal.self, from: removed.stdoutBytes).removed
                            == owner.identity.fingerprint
                    )
                    try await agent.restartAfterMutation()
                    _ = try await owner.refused(
                        ["device", "access"],
                        diagnostic: "does not trust this computer's key"
                    )
                    let remaining = try await other.keys()
                    #expect(
                        remaining.count == 3
                            && !remaining.contains { $0.fingerprint == owner.identity.fingerprint }
                    )
                    try await other.access(shape: "closed", role: "owner", display: true)
                    let oldOwnerRefusal = try await owner.refused(
                        ["device", "keys", "list"],
                        diagnostic: "does not trust this computer's key"
                    )
                    let refusedFingerprint = WendyE2EShellResult.readableErrorText(
                        oldOwnerRefusal.stderr
                    ).contains(owner.identity.fingerprint)
                    #expect(refusedFingerprint)
                    // Finish normal ownership handoff by removing this run's
                    // remaining viewer keys through the retained owner's CLI.
                    for computer in [viewer, operatorKey] {
                        let receipt = try await other.success(
                            [
                                "device", "keys", "remove", computer.identity.fingerprint, "--yes",
                            ],
                            json: false
                        )
                        #expect(
                            receipt.stdout.contains("Removed")
                                && receipt.stdout.contains(computer.identity.fingerprint)
                        )
                        try await agent.restartAfterMutation()
                    }
                    let onlyRemainingOwner = try await other.keys()
                    #expect(
                        onlyRemainingOwner.count == 1
                            && onlyRemainingOwner[0].fingerprint == other.identity.fingerprint
                            && onlyRemainingOwner[0].role == "owner"
                    )
                    try await other.access(shape: "closed", role: "owner", display: true)
                    // Cleanup terminates this private process and removes its entire
                    // state. Historical reopen/reclose assertions are not credited.
                }
            }
        #endif
    }
    /** Whole public output from the actual CLI is the teammate exchange input.
     Both text/JSON file import and subsequent stdin import use legitimate keys;
     removing and re-adding the same key proves the changed role on the real Agent. */
    @Test(.timeLimit(.minutes(3)))
    func `A01 accepts whole public output by file and stdin`() async throws {
        #if os(Linux)
            let artifacts = URL(
                fileURLWithPath: try WendyE2ERecorder(
                    filePath: #filePath,
                    function: #function,
                    line: #line
                ).testDirectoryPath
            )
            try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
                let agent = try AuthModesOwnedAgent(cli: cli, artifacts: artifacts)
                try await agent.withCleanup { agent in
                    let owner = try await AuthModesComputer.create(
                        cli: cli,
                        root: agent.root,
                        name: "exchange-owner",
                        address: agent.address
                    )
                    try await agent.start()
                    _ = try await owner.success(["device", "access", "close", "--yes"])
                    try await agent.restartAfterMutation()
                    try await owner.access(shape: "closed", role: "owner")
                    for json in [false, true] {
                        let computer = try await AuthModesComputer.create(
                            cli: cli,
                            root: agent.root,
                            name: json ? "json-computer" : "text-computer",
                            address: agent.address
                        )
                        let privateBefore = try Data(
                            contentsOf: URL(fileURLWithPath: computer.identity.path)
                        )
                        if json {
                            try computer.identity.stdoutBytes.write(to: computer.publicExport)
                        }
                        let added = try await owner.success(
                            [
                                "device", "keys", "add", computer.publicExport.path,
                                "--role", "operator", "--label", computer.name,
                            ],
                            json: false
                        )
                        #expect(
                            added.stdout == "Trusted " + computer.identity.fingerprint
                                + " as operator.\n"
                        )
                        let fileEntries = try await owner.keys().filter {
                            $0.fingerprint == computer.identity.fingerprint
                        }
                        try #require(fileEntries.count == 1)
                        let entry = fileEntries[0]
                        #expect(
                            entry.role == "operator" && entry.label == computer.name
                                && entry.addedBy == owner.identity.fingerprint
                        )
                        try await computer.access(shape: "closed", role: "operator", display: true)
                        let removed = try await owner.success(
                            [
                                "device", "keys", "remove", computer.identity.fingerprint, "--yes",
                            ],
                            json: false
                        )
                        #expect(
                            removed.stdout.contains("Removed")
                                && removed.stdout.contains(computer.identity.fingerprint)
                        )
                        try await agent.restartAfterMutation()
                        #expect(
                            try await !owner.keys().contains {
                                $0.fingerprint == computer.identity.fingerprint
                            }
                        )
                        let imported = try await owner.addFromStdinOutput(
                            computer,
                            role: "viewer",
                            label: computer.name,
                            json: false,
                            timeoutSeconds: 10
                        )
                        #expect(
                            String(decoding: imported, as: UTF8.self) == "Trusted "
                                + computer.identity.fingerprint + " as viewer.\n"
                        )
                        try await computer.access(shape: "closed", role: "viewer", display: true)
                        let listed = try await owner.keys().filter {
                            $0.fingerprint == computer.identity.fingerprint
                        }
                        #expect(
                            listed.count == 1 && listed[0].role == "viewer"
                                && listed[0].label == computer.name
                                && listed[0].addedBy == owner.identity.fingerprint
                                && !(listed[0].thisComputer ?? false)
                        )
                        try AuthModesDirectCLI.requireUnchanged(
                            privateBefore,
                            at: computer.identity.path
                        )
                    }
                    #expect(try await owner.keys().count == 3)
                    try await owner.access(shape: "closed", role: "owner")
                }
            }
        #endif
    }

    /** Public-only unsupported algorithm inputs replace runtime fixture-key
     generation. Every refusal is through the ordinary owner CLI; raw handler
     admission remains separate defensive unit evidence. */
    @Test(.timeLimit(.minutes(3)))
    func `A10 unsupported public exports preserve the owned trusted inventory`() async throws {
        #if os(Linux)
            let artifacts = URL(
                fileURLWithPath: try WendyE2ERecorder(
                    filePath: #filePath,
                    function: #function,
                    line: #line
                ).testDirectoryPath
            )
            try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
                let agent = try AuthModesOwnedAgent(cli: cli, artifacts: artifacts)
                try await agent.withCleanup { agent in
                    let owner = try await AuthModesComputer.create(
                        cli: cli,
                        root: agent.root,
                        name: "input-owner",
                        address: agent.address
                    )
                    try await agent.start()
                    _ = try await owner.success(["device", "access", "close", "--yes"])
                    try await agent.restartAfterMutation()
                    try await owner.access(shape: "closed", role: "owner")
                    let state = agent.config.appendingPathComponent("trusted-keys.json")
                    let beforeState = try Data(contentsOf: state)
                    let beforeKeys = try await owner.keys()
                    for (name, pem) in AuthModesPublicKeyInputs.unsupported.sorted(by: {
                        $0.key < $1.key
                    }) {
                        let input = agent.root.appendingPathComponent(
                            "unsupported-" + name + ".pem"
                        )
                        let data = Data((pem + "\n").utf8)
                        try AuthModesDirectCLI.requirePublic(data, Data())
                        try data.write(to: input, options: .withoutOverwriting)
                        _ = try await owner.refused(
                            [
                                "device", "keys", "add", input.path,
                                "--role", "viewer",
                            ],
                            diagnostic: "trusted keys must be ML-DSA-65"
                        )
                        let unchanged = try Data(contentsOf: state) == beforeState
                        #expect(
                            unchanged,
                            "Unsupported public export must not alter persisted ownership"
                        )
                        #expect(try await owner.keys() == beforeKeys)
                        try await owner.access(shape: "closed", role: "owner")
                    }
                }
            }
        #endif
    }

    /** Prepared public stream journey. A fresh event in this Agent's private
     telemetry establishes the operator stream before normal owner removal.
     This does not substitute a stopped mock server for production revocation. */
    @Test(.timeLimit(.minutes(3)))
    func `A09 normal owner removal ends the owned operator stream`() async throws {
        #if os(Linux)
            let artifacts = URL(
                fileURLWithPath: try WendyE2ERecorder(
                    filePath: #filePath,
                    function: #function,
                    line: #line
                ).testDirectoryPath
            )
            try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
                let agent = try AuthModesOwnedAgent(cli: cli, artifacts: artifacts)
                try await agent.withCleanup { agent in
                    let owner = try await AuthModesComputer.create(
                        cli: cli,
                        root: agent.root,
                        name: "stream-owner",
                        address: agent.address
                    )
                    let operatorKey = try await AuthModesComputer.create(
                        cli: cli,
                        root: agent.root,
                        name: "stream-operator",
                        address: agent.address
                    )
                    let identity = try Data(
                        contentsOf: URL(fileURLWithPath: operatorKey.identity.path)
                    )
                    try await agent.start()
                    _ = try await owner.success(["device", "access", "close", "--yes"])
                    try await agent.restartAfterMutation()
                    _ = try await owner.success([
                        "device", "keys", "add", operatorKey.publicExport.path,
                        "--role", "operator", "--label", operatorKey.name,
                    ])
                    try await operatorKey.access(shape: "closed", role: "operator")
                    try await AuthModesStreamRevocation.run(
                        owner: owner,
                        operatorKey: operatorKey,
                        evidence: .operatorAdded,
                        artifacts: artifacts,
                        verifyTarget: { try await agent.requireRunning() },
                        afterRemoval: { try await agent.restartAfterMutation() }
                    )
                    try AuthModesDirectCLI.requireUnchanged(identity, at: operatorKey.identity.path)
                }
            }
        #endif
    }

}
