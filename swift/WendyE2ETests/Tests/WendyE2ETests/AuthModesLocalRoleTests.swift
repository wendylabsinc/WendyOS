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
                    let humanClose = try await owner.run(
                        ["device", "access", "close"],
                        json: false
                    )
                    let humanCloseExit = try #require(humanClose.result.status.exitCode)
                    try #require(humanCloseExit != 0 && humanClose.stdoutBytes.isEmpty)
                    let expectedCloseRefusal =
                        "✗ Closing the device lets only trusted keys in: this computer's key becomes its owner, and every other computer needs an owner to add its key; pass --yes to go ahead\n"
                    try #require(humanClose.stderr == expectedCloseRefusal)
                    try #require(!FileManager.default.fileExists(atPath: state.path))
                    try await owner.access(shape: "open")
                    try await agent.requireRunning()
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
                    struct CLIRefusal: Decodable {
                        struct Details: Decodable {
                            let code: String?
                            let message: String
                            let retryable: Bool?
                        }
                        let error: Details
                    }
                    let signedOutInventory = try await owner.success(["device", "keys", "list"])
                    func requireSignedOutState() async throws {
                        let listed = try await owner.success(["device", "keys", "list"])
                        let inventoryEqual = listed.stdoutBytes == signedOutInventory.stdoutBytes
                        let diskEqual = try Data(contentsOf: state) == onlyOwner
                        try #require(inventoryEqual && diskEqual)
                        try await owner.access(shape: "closed", role: "owner")
                    }
                    try await requireSignedOutState()
                    let initialStrangerRefusal = try await stranger.refused(
                        ["device", "access"],
                        diagnostic: "does not trust this computer's key"
                    )
                    let untrustedExit = try #require(initialStrangerRefusal.result.status.exitCode)
                    try #require(untrustedExit != 0)
                    try #require(initialStrangerRefusal.stdoutBytes.isEmpty)
                    _ = try AuthModesJSON.object(initialStrangerRefusal.stderr)
                    let untrusted = try JSONDecoder().decode(
                        CLIRefusal.self,
                        from: initialStrangerRefusal.stderrBytes
                    ).error
                    let jsonNamesComputer =
                        untrusted.message.range(of: stranger.identity.fingerprint) != nil
                    let jsonHasOwnerGuidance = untrusted.message.range(of: "owner") != nil
                    let jsonHidesTrustedOwner =
                        initialStrangerRefusal.stderr.range(of: owner.identity.fingerprint) == nil
                    try #require(untrusted.code == "device_auth_required")
                    try #require(untrusted.retryable == false)
                    try #require(
                        jsonNamesComputer,
                        "Signed-out refusal must identify this computer"
                    )
                    try #require(
                        jsonHasOwnerGuidance,
                        "Signed-out refusal must explain owner assistance"
                    )
                    try #require(
                        jsonHidesTrustedOwner,
                        "Refusal must not disclose the trusted owner"
                    )
                    try await requireSignedOutState()
                    let humanRefusal = try await stranger.run(["device", "access"], json: false)
                    let humanExit = try #require(humanRefusal.result.status.exitCode)
                    let humanDiagnostic = humanRefusal.stdout + humanRefusal.stderr
                    let humanNamesComputer =
                        humanDiagnostic.range(of: stranger.identity.fingerprint) != nil
                    let humanHasOwnerGuidance = humanDiagnostic.range(of: "owner") != nil
                    let humanHidesTrustedOwner =
                        humanDiagnostic.range(of: owner.identity.fingerprint) == nil
                    try #require(humanExit != 0)
                    try #require(humanNamesComputer)
                    try #require(humanHasOwnerGuidance)
                    try #require(humanHidesTrustedOwner)
                    try await requireSignedOutState()
                    print(
                        "A05 signed-out refusal: human fingerprint/guidance, JSON device_auth_required/retryable=false, no trusted-owner disclosure verified"
                    )

                    let labelBytes = Array(
                        (ProcessInfo.processInfo.hostName + "/" + NSUserName()).utf8.prefix(128)
                    )
                    var label = labelBytes
                    while String(validating: label, as: UTF8.self) == nil { label.removeLast() }
                    let expectedKeys: [String: (role: String, label: String, addedBy: String)] = [
                        owner.identity.fingerprint: (
                            "owner", String(decoding: label, as: UTF8.self), ""
                        ),
                        viewer.identity.fingerprint: (
                            "viewer", "viewer fixture", owner.identity.fingerprint
                        ),
                        operatorKey.identity.fingerprint: (
                            "operator", "operator fixture", owner.identity.fingerprint
                        ),
                        other.identity.fingerprint: (
                            "owner", "owner fixture", owner.identity.fingerprint
                        ),
                    ]
                    struct ListedKey: Decodable, Sendable {
                        let fingerprint: String
                        let role: String
                        let label: String?
                        let addedAt: String?
                        let addedBy: String?
                        let thisComputer: Bool?
                    }
                    struct KeyInventory: Decodable { let keys: [ListedKey] }
                    func expectListing(
                        _ computer: AuthModesComputer,
                        fingerprints: Set<String>
                    ) async throws {
                        let json = try await computer.success(["device", "keys", "list"])
                        let keys = try JSONDecoder().decode(
                            KeyInventory.self,
                            from: json.stdoutBytes
                        ).keys
                        try #require(
                            keys.count == fingerprints.count
                                && Set(keys.map(\.fingerprint)) == fingerprints
                        )
                        let human = try await computer.success(
                            ["device", "keys", "list"],
                            json: false
                        )
                        var lines = human.stdout.components(separatedBy: "\n")
                        if lines.last == "" { lines.removeLast() }
                        try #require(lines.count == keys.count + 1)
                        let header = lines.removeFirst().split(whereSeparator: \.isWhitespace)
                        try #require(
                            header == ["FINGERPRINT", "ROLE", "LABEL", "ADDED", "ADDED", "BY"]
                        )
                        for key in keys {
                            let expected = try #require(expectedKeys[key.fingerprint])
                            let current = key.fingerprint == computer.identity.fingerprint
                            try #require(
                                key.role == expected.role && (key.label ?? "") == expected.label
                                    && (key.addedBy ?? "") == expected.addedBy
                                    && (key.thisComputer ?? false) == current
                            )
                            let addedAt = try #require(key.addedAt)
                            try #require(ISO8601DateFormatter().date(from: addedAt) != nil)
                            let matching = lines.filter {
                                $0.hasPrefix(key.fingerprint + " ")
                            }
                            try #require(matching.count == 1)
                            let displayedLabel =
                                expected.label + (current ? " (this computer)" : "")
                            let fields = [key.fingerprint, expected.role, displayedLabel, addedAt]
                            var pattern =
                                "^"
                                + fields.map {
                                    NSRegularExpression.escapedPattern(for: $0)
                                }.joined(separator: "[ \t]+")
                            if !expected.addedBy.isEmpty {
                                pattern +=
                                    "[ \t]+"
                                    + NSRegularExpression.escapedPattern(for: expected.addedBy)
                            }
                            pattern += "[ \t]*$"
                            let exactFields =
                                matching[0].range(of: pattern, options: .regularExpression) != nil
                            try #require(
                                exactFields,
                                "Human key row must match its actual JSON fields and caller identity"
                            )
                        }
                        print(
                            "A06 listing: caller=\(computer.name), count=\(keys.count), human/JSON fields verified"
                        )
                    }
                    var listedFingerprints: Set<String> = [owner.identity.fingerprint]
                    try await expectListing(owner, fingerprints: listedFingerprints)
                    for (computer, role) in [
                        (viewer, "viewer"), (operatorKey, "operator"), (other, "owner"),
                    ] {
                        let output = try await owner.success([
                            "device", "keys", "add", computer.publicExport.path, "--role", role,
                            "--label", role + " fixture",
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
                        listedFingerprints.insert(computer.identity.fingerprint)
                        try await expectListing(owner, fingerprints: listedFingerprints)
                    }
                    try await expectListing(other, fingerprints: listedFingerprints)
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

                    let beforeConsent = try Data(contentsOf: state)
                    let inventoryBeforeConsent = try await owner.success(["device", "keys", "list"])
                    let consentCommands: [(String, [String], String)] = [
                        (
                            "access open without yes", ["device", "access", "open"],
                            "Opening the device drops every trusted key and lets anyone on its network in; pass --yes to go ahead"
                        ),
                        (
                            "keys remove without yes",
                            ["device", "keys", "remove", viewer.identity.fingerprint],
                            "Removing key " + viewer.identity.fingerprint
                                + " stops it reaching the device; if it is this computer's key, this computer loses access; pass --yes to go ahead"
                        ),
                    ]
                    for (operation, arguments, message) in consentCommands {
                        // --yes is diagnostic text here, never an argv flag.
                        let human = try await owner.run(arguments, json: false)
                        let humanExit = try #require(human.result.status.exitCode)
                        try #require(humanExit != 0 && human.stdoutBytes.isEmpty)
                        try #require(human.stderr == "✗ " + message + "\n")
                        let humanStateUnchanged = try Data(contentsOf: state) == beforeConsent
                        try #require(humanStateUnchanged)
                        let humanInventory = try await owner.success(["device", "keys", "list"])
                        let humanInventoryUnchanged =
                            humanInventory.stdoutBytes == inventoryBeforeConsent.stdoutBytes
                        try #require(humanInventoryUnchanged)
                        let refused = try await owner.refused(arguments, diagnostic: "pass --yes")
                        let exit = try #require(refused.result.status.exitCode)
                        try #require(exit != 0)
                        try #require(refused.stdoutBytes.isEmpty)
                        _ = try AuthModesJSON.object(refused.stderr)
                        let diagnostic = try JSONDecoder().decode(
                            CLIRefusal.self,
                            from: refused.stderrBytes
                        )
                        let expectedConsentRefusal = diagnostic.error.message == message
                        try #require(expectedConsentRefusal)
                        let stateUnchanged = try Data(contentsOf: state) == beforeConsent
                        try #require(stateUnchanged)
                        let inventory = try await owner.success(["device", "keys", "list"])
                        let inventoryUnchanged =
                            inventory.stdoutBytes == inventoryBeforeConsent.stdoutBytes
                        try #require(inventoryUnchanged)
                        try await owner.access(shape: "closed", role: "owner")
                        try await agent.requireRunning()
                        print(
                            "A04 missing consent: operation=\(operation), state/inventory/Closed owner verified"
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
                    let markerAttributes = try FileManager.default.attributesOfItem(
                        atPath: marker.path
                    )
                    try #require(markerAttributes[.type] as? FileAttributeType == .typeRegular)
                    let markerMode = markerAttributes[.posixPermissions] as? NSNumber
                    #expect(markerMode?.intValue == 0o600)
                    #expect(try await builderStatus().builder_enabled)
                    _ = try await operatorKey.refused(
                        ["device", "build-host", "disable"],
                        diagnostic: "owner role"
                    )
                    // Observe the enabled state and exact marker immediately after
                    // refusal, before the owner's normal disable can change it.
                    let retainedAttributes = try FileManager.default.attributesOfItem(
                        atPath: marker.path
                    )
                    try #require(retainedAttributes[.type] as? FileAttributeType == .typeRegular)
                    let retainedMode = retainedAttributes[.posixPermissions] as? NSNumber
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
                    let duplicateUnchanged = try Data(contentsOf: state) == beforeRefusals
                    try #require(duplicateUnchanged)
                    try await operatorKey.access(shape: "closed", role: "operator", display: true)
                    let inventoryBeforeRefusals = try await owner.success([
                        "device", "keys", "list",
                    ])
                    for (computer, role) in [(viewer, "viewer"), (operatorKey, "operator")] {
                        let commands: [(String, [String])] = [
                            ("keys list", ["device", "keys", "list"]),
                            (
                                "keys add",
                                [
                                    "device", "keys", "add", computer.publicExport.path, "--role",
                                    "owner",
                                ]
                            ),
                            (
                                "keys remove",
                                ["device", "keys", "remove", owner.identity.fingerprint, "--yes"]
                            ),
                            ("access open", ["device", "access", "open", "--yes"]),
                            ("access keyless on", ["device", "access", "keyless", "on"]),
                            ("access close", ["device", "access", "close", "--yes"]),
                        ]
                        for (operation, arguments) in commands {
                            let refused = try await computer.refused(
                                arguments,
                                diagnostic: "owner role"
                            )
                            let exit = try #require(refused.result.status.exitCode)
                            try #require(exit != 0 && refused.stdoutBytes.isEmpty)
                            _ = try AuthModesJSON.object(refused.stderr)
                            let diagnostic = try JSONDecoder().decode(
                                CLIRefusal.self,
                                from: refused.stderrBytes
                            )
                            let ownerRefusal =
                                diagnostic.error.message
                                == "this needs the owner role and your key has \(role); ask the device's owner for a higher role"
                            try #require(
                                ownerRefusal,
                                "Only the expected ordinary owner-role refusal is accepted"
                            )
                            let stateUnchanged = try Data(contentsOf: state) == beforeRefusals
                            try #require(
                                stateUnchanged,
                                "Each nonowner refusal must preserve complete stored state"
                            )
                            let inventory = try await owner.success(["device", "keys", "list"])
                            let inventoryUnchanged =
                                inventory.stdoutBytes == inventoryBeforeRefusals.stdoutBytes
                            try #require(
                                inventoryUnchanged,
                                "Each refusal must preserve the complete public inventory"
                            )
                            let result = try await owner.success(["device", "access"])
                            let access = try JSONDecoder().decode(
                                AuthModesComputer.Access.self,
                                from: result.stdoutBytes
                            )
                            try #require(
                                access
                                    == AuthModesComputer.Access(
                                        shape: "closed",
                                        yourRole: "owner",
                                        keylessApps: false
                                    )
                            )
                            try await agent.requireRunning()
                            print(
                                "A06 refusal: role=\(role), operation=\(operation), state/inventory/Closed owner verified"
                            )
                        }
                    }
                    let refusalsUnchanged = try Data(contentsOf: state) == beforeRefusals
                    #expect(refusalsUnchanged)
                    // Preserve the default journey's four-identity context for
                    // normal unsupported public-export refusals, in both formats.
                    for (name, pem) in AuthModesPublicKeyInputs.unsupported.sorted(by: {
                        $0.key < $1.key
                    }) {
                        let input = agent.root.appendingPathComponent("four-key-" + name + ".pem")
                        let data = Data((pem + "\n").utf8)
                        try AuthModesDirectCLI.requirePublic(data, Data())
                        try data.write(to: input, options: .withoutOverwriting)
                        try await expectKeyInputRefusal(
                            owner: owner,
                            agent: agent,
                            arguments: ["device", "keys", "add", input.path, "--role", "viewer"],
                            diagnostic: "trusted keys must be ML-DSA-65",
                            state: state,
                            expectedState: beforeRefusals,
                            expectedInventory: inventoryBeforeRefusals.stdoutBytes
                        )
                    }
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
                        let parsedSwitch = try AuthModesJSON.object(changed.stdout)
                        let switchObject = try #require(parsedSwitch as? [String: Any])
                        try #require(Set(switchObject.keys) == ["keylessApps"])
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
                            stranger.identity.fingerprint, "--yes",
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
                    let parsedRemoval = try AuthModesJSON.object(removed.stdout)
                    let removalObject = try #require(parsedRemoval as? [String: Any])
                    try #require(Set(removalObject.keys) == ["removed"])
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
                    var exchanges: [[String: Any]] = []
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
                        let shown = try await computer.run(
                            ["auth", "local-key", "show"],
                            json: json,
                            device: false
                        )
                        try shown.result.requireSuccess()
                        try #require(shown.stderr.isEmpty)
                        let shownFingerprint = shown.stdout.contains(computer.identity.fingerprint)
                        try #require(shownFingerprint)
                        try shown.stdoutBytes.write(to: computer.publicExport)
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
                        try #require(listed.count == 1)
                        let wholeOutputRetained =
                            try Data(contentsOf: computer.publicExport) == shown.stdoutBytes
                        try #require(wholeOutputRetained)
                        exchanges.append([
                            "format": json ? "JSON" : "human",
                            "exportBytes": shown.stdoutBytes.count,
                            "wholeOutputRetained": wholeOutputRetained,
                            "shownFingerprint": computer.identity.fingerprint,
                            "fileInventoryFingerprint": entry.fingerprint,
                            "fileRole": entry.role,
                            "stdinInventoryFingerprint": listed[0].fingerprint,
                            "stdinRole": listed[0].role, "addedBy": listed[0].addedBy ?? "",
                        ])
                        try AuthModesDirectCLI.requireUnchanged(
                            privateBefore,
                            at: computer.identity.path
                        )
                    }
                    let finalInventoryCount = try await owner.keys().count
                    try #require(finalInventoryCount == 3)
                    try await owner.access(shape: "closed", role: "owner")
                    try JSONSerialization.data(
                        withJSONObject: [
                            "exchanges": exchanges, "finalInventoryCount": finalInventoryCount,
                            "ownerFingerprint": owner.identity.fingerprint,
                        ],
                        options: [.sortedKeys]
                    ).write(to: artifacts.appendingPathComponent("auth-modes-public-exchange.json"))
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
                    var beforeState = try Data(contentsOf: state)
                    var beforeInventory = try await owner.success(["device", "keys", "list"])
                    let privateKey = owner.directory.appendingPathComponent(
                        "local-operator-key.pem"
                    )
                    let privateBefore = try Data(contentsOf: privateKey)
                    for (name, pem) in AuthModesPublicKeyInputs.unsupported.sorted(by: {
                        $0.key < $1.key
                    }) {
                        let input = agent.root.appendingPathComponent(
                            "unsupported-" + name + ".pem"
                        )
                        let data = Data((pem + "\n").utf8)
                        try AuthModesDirectCLI.requirePublic(data, Data())
                        try data.write(to: input, options: .withoutOverwriting)
                        try await expectKeyInputRefusal(
                            owner: owner,
                            agent: agent,
                            arguments: ["device", "keys", "add", input.path, "--role", "viewer"],
                            diagnostic: "trusted keys must be ML-DSA-65",
                            state: state,
                            expectedState: beforeState,
                            expectedInventory: beforeInventory.stdoutBytes
                        )
                        print("A10 public input refusal: " + name)
                    }
                    let teammate = try await AuthModesComputer.create(
                        cli: cli,
                        root: agent.root,
                        name: "input-teammate",
                        address: agent.address
                    )
                    let boundaryLabel = String(repeating: "x", count: 128)
                    try await expectKeyInputRefusal(
                        owner: owner,
                        agent: agent,
                        arguments: [
                            "device", "keys", "add", teammate.publicExport.path, "--role", "viewer",
                            "--label", boundaryLabel + "x",
                        ],
                        diagnostic: "a key label is at most 128 bytes of printable text",
                        state: state,
                        expectedState: beforeState,
                        expectedInventory: beforeInventory.stdoutBytes
                    )
                    print("A10 public input refusal: 129-byte label")
                    try await expectKeyInputRefusal(
                        owner: owner,
                        agent: agent,
                        arguments: [
                            "device", "keys", "add", teammate.publicExport.path, "--role", "viewer",
                            "--label", "invalid\nlabel",
                        ],
                        diagnostic: "a key label is at most 128 bytes of printable text",
                        state: state,
                        expectedState: beforeState,
                        expectedInventory: beforeInventory.stdoutBytes
                    )
                    print("A10 ordinary two-line pasted label refused without changing state")
                    let added = try await owner.success(
                        [
                            "device", "keys", "add", teammate.publicExport.path, "--role", "viewer",
                            "--label", boundaryLabel,
                        ],
                        json: false
                    )
                    try #require(
                        added.stdout == "Trusted " + teammate.identity.fingerprint + " as viewer.\n"
                    )
                    let listed = try await owner.keys()
                    try #require(listed.count == 2)
                    let matching = listed.filter { $0.fingerprint == teammate.identity.fingerprint }
                    let key = try #require(matching.first)
                    try #require(matching.count == 1)
                    try #require(key.role == "viewer")
                    try #require(key.label == boundaryLabel)
                    try #require(key.addedBy == owner.identity.fingerprint)
                    let human = try await owner.success(["device", "keys", "list"], json: false)
                    let rows = human.stdout.components(separatedBy: "\n").filter {
                        $0.hasPrefix(teammate.identity.fingerprint + " ")
                    }
                    try #require(rows.count == 1)
                    let fields = rows[0].split(whereSeparator: \.isWhitespace)
                    try #require(fields.count == 5)
                    try #require(fields[0] == teammate.identity.fingerprint)
                    try #require(fields[1] == "viewer")
                    try #require(fields[2] == boundaryLabel)
                    try #require(ISO8601DateFormatter().date(from: String(fields[3])) != nil)
                    try #require(fields[4] == owner.identity.fingerprint)
                    try await teammate.access(shape: "closed", role: "viewer")
                    print(
                        "A10 128-byte label: default-format acknowledgment and human/JSON viewer row verified"
                    )
                    beforeState = try Data(contentsOf: state)
                    beforeInventory = try await owner.success(["device", "keys", "list"])
                    let junk = agent.root.appendingPathComponent("mistaken-public-export.txt")
                    try Data("not a public key".utf8).write(to: junk, options: .withoutOverwriting)
                    let mistakenInputs: [(String, [String], String)] = [
                        (
                            "junk public export",
                            ["device", "keys", "add", junk.path, "--role", "viewer"],
                            "no PEM \"PUBLIC KEY\" block found; pass the output of 'wendy auth local-key show'"
                        ),
                        (
                            "private instead of public export",
                            ["device", "keys", "add", privateKey.path, "--role", "viewer"],
                            "this is a private key; pass the public key ('wendy auth local-key show' prints it)"
                        ),
                        (
                            "missing role",
                            ["device", "keys", "add", owner.publicExport.path],
                            "required flag(s) \"role\" not set"
                        ),
                        (
                            "unrecognized role",
                            ["device", "keys", "add", owner.publicExport.path, "--role", "root"],
                            "--role must be owner, operator or viewer, not \"root\""
                        ),
                    ]
                    for (name, arguments, diagnostic) in mistakenInputs {
                        try await expectKeyInputRefusal(
                            owner: owner,
                            agent: agent,
                            arguments: arguments,
                            diagnostic: diagnostic,
                            state: state,
                            expectedState: beforeState,
                            expectedInventory: beforeInventory.stdoutBytes
                        )
                        print("A10 public input refusal: " + name)
                    }
                    try await expectKeyInputRefusal(
                        owner: owner,
                        agent: agent,
                        arguments: ["device", "keys", "add", "-", "--role", "viewer"],
                        diagnostic:
                            "no PEM \"PUBLIC KEY\" block found; pass the output of 'wendy auth local-key show'",
                        state: state,
                        expectedState: beforeState,
                        expectedInventory: beforeInventory.stdoutBytes,
                        stdin: Data("not a key".utf8)
                    )
                    print("A10 ordinary non-key stdin refused in human and JSON modes")
                    try AuthModesDirectCLI.requireUnchanged(privateBefore, at: privateKey.path)
                }
            }
        #endif
    }

    /// Passive saved inputs are installed only while this private Agent is
    /// stopped. Recovery uses its own valid backup; Closed state is disposed.
    @Test(.timeLimit(.minutes(3)))
    func `A29 passive saved state retains protective Closed startup and recovers its own backup`()
        async throws
    {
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
                        name: "recovery-owner",
                        address: agent.address
                    )
                    let operatorKey = try await AuthModesComputer.create(
                        cli: cli,
                        root: agent.root,
                        name: "recovery-operator",
                        address: agent.address
                    )
                    try await agent.start()
                    _ = try await owner.success(["device", "access", "close", "--yes"])
                    try await agent.restartAfterMutation()
                    _ = try await owner.success([
                        "device", "keys", "add", operatorKey.publicExport.path,
                        "--role", "operator", "--label", operatorKey.name,
                    ])
                    let state = agent.config.appendingPathComponent("trusted-keys.json")
                    let before = try Data(contentsOf: state)
                    let inventory = try await owner.success(["device", "keys", "list"])
                    let backup = agent.root.appendingPathComponent("trusted-keys.backup.json")
                    try before.write(to: backup, options: .withoutOverwriting)
                    try FileManager.default.setAttributes(
                        [.posixPermissions: 0o600],
                        ofItemAtPath: backup.path
                    )
                    try await agent.finish()
                    var incompatible = try #require(
                        AuthModesJSON.object(String(decoding: before, as: UTF8.self))
                            as? [String: Any]
                    )
                    var keys = try #require(incompatible["keys"] as? [[String: Any]])
                    try #require(keys.count == 2)
                    // The second row is the operator added above; preserve every
                    // other field from this fixture's actual valid saved state.
                    try #require(keys[1]["role"] as? String == "operator")
                    keys[1]["role"] = "retired-role"
                    incompatible["keys"] = keys
                    let incompatibleBytes = try JSONSerialization.data(withJSONObject: incompatible)
                    let inputs: [(String, Data, Int, String)] = [
                        (
                            "truncated", Data(before.prefix(before.count / 2)), 0o600,
                            "parsing trusted keys"
                        ),
                        ("group writable", before, 0o660, "writable by group or others"),
                        ("incompatible saved role", incompatibleBytes, 0o600, "unknown role"),
                        (
                            "missing owner", Data(#"{"shape":"closed","keys":[]}"#.utf8), 0o600,
                            "a closed device needs at least one owner key"
                        ),
                        (
                            "unrecognized saved-state shape",
                            Data(#"{"shape":"open","keys":[]}"#.utf8), 0o600,
                            #"shape is \"open\"; the file only exists for a closed device"#
                        ),
                    ]
                    var savedStateReceipts: [[String: Any]] = []
                    for (name, data, mode, diagnostic) in inputs {
                        try data.write(to: state)
                        try FileManager.default.setAttributes(
                            [.posixPermissions: mode],
                            ofItemAtPath: state.path
                        )
                        try await agent.start()
                        let refused = try await owner.refused(
                            ["device", "apps", "list"],
                            diagnostic: "does not trust this computer's key"
                        )
                        let exit = try #require(refused.result.status.exitCode)
                        try #require(exit != 0)
                        try #require(refused.stdoutBytes.isEmpty)
                        _ = try AuthModesJSON.object(refused.stderr)
                        try await agent.requireUnusableStoreDiagnostic(diagnostic)
                        let retained = try Data(contentsOf: state) == data
                        try #require(retained)
                        let actualMode =
                            try FileManager.default.attributesOfItem(atPath: state.path)[
                                .posixPermissions
                            ] as? NSNumber
                        try #require(actualMode?.intValue == mode)
                        let protectivePID = try await agent.actualPID()
                        savedStateReceipts.append([
                            "name": name, "PID": protectivePID, "mode": mode,
                            "retainedByteCount": data.count, "exactBytesRetained": retained,
                            "diagnostic": diagnostic,
                        ])
                        print(
                            "A29 passive saved-state case: " + name
                                + ", retained input and live protective Closed PID verified"
                        )
                        try await agent.finish()
                    }
                    try Data(contentsOf: backup).write(to: state)
                    try FileManager.default.setAttributes(
                        [.posixPermissions: 0o600],
                        ofItemAtPath: state.path
                    )
                    try await agent.start()
                    try await owner.access(shape: "closed", role: "owner", display: true)
                    try await operatorKey.access(shape: "closed", role: "operator", display: true)
                    let restored = try Data(contentsOf: state) == before
                    try #require(restored)
                    let recoveredInventory = try await owner.success(["device", "keys", "list"])
                    let inventoryRestored = recoveredInventory.stdoutBytes == inventory.stdoutBytes
                    try #require(inventoryRestored)
                    print("A29 own valid backup restored identical owners and metadata")
                    let configAttributes = try FileManager.default.attributesOfItem(
                        atPath: agent.config.path
                    )
                    try #require(configAttributes[.type] as? FileAttributeType == .typeDirectory)
                    let permissions = try #require(
                        (configAttributes[.posixPermissions] as? NSNumber)?.intValue
                    )
                    let beforePID = try await agent.actualPID()
                    var refusals: [[String: Any]] = []
                    do {
                        try FileManager.default.setAttributes(
                            [.posixPermissions: 0o500],
                            ofItemAtPath: agent.config.path
                        )
                        defer {
                            do {
                                try FileManager.default.setAttributes(
                                    [.posixPermissions: permissions],
                                    ofItemAtPath: agent.config.path
                                )
                            } catch {
                                Issue.record(error, "A29 config permissions could not be restored")
                            }
                        }
                        for json in [false, true] {
                            let refused = try await owner.run(
                                ["device", "access", "keyless", "on"],
                                json: json
                            )
                            let exit = try #require(refused.result.status.exitCode)
                            try #require(exit != 0 && refused.stdoutBytes.isEmpty)
                            if json { _ = try AuthModesJSON.object(refused.stderr) }
                            let diagnostic = WendyE2EShellResult.readableErrorText(refused.stderr)
                            let expectedStorageError =
                                diagnostic.contains("writing trusted keys:")
                                && diagnostic.contains("permission denied")
                            try #require(
                                expectedStorageError,
                                "Owner keyless change must report its actual persistence refusal"
                            )
                            let retainedBytes = try Data(contentsOf: state) == before
                            try #require(retainedBytes)
                            let currentInventory = try await owner.success([
                                "device", "keys", "list",
                            ])
                            let sameInventory =
                                currentInventory.stdoutBytes == inventory.stdoutBytes
                            try #require(sameInventory)
                            try await owner.access(shape: "closed", role: "owner")
                            try await operatorKey.access(shape: "closed", role: "operator")
                            let livePID = try await agent.actualPID()
                            try #require(livePID == beforePID)
                            refusals.append([
                                "format": json ? "JSON" : "human", "exit": exit,
                                "diagnostic": diagnostic, "PID": livePID,
                                "sameLivePID": true, "exactStateRetained": retainedBytes,
                                "exactInventoryRetained": sameInventory,
                            ])
                        }
                    }
                    let restoredMode =
                        try FileManager.default.attributesOfItem(atPath: agent.config.path)[
                            .posixPermissions
                        ] as? NSNumber
                    try #require(restoredMode?.intValue == permissions)
                    _ = try await owner.success(["device", "access", "keyless", "on"])
                    try await agent.restartAfterMutation()
                    let onPID = try await agent.actualPID()
                    try #require(onPID != beforePID)
                    try await owner.access(
                        shape: "closed",
                        role: "owner",
                        keyless: true,
                        display: true
                    )
                    try await operatorKey.access(
                        shape: "closed",
                        role: "operator",
                        keyless: true,
                        display: true
                    )
                    let onBytes = try Data(contentsOf: state)
                    struct SavedAccess: Decodable {
                        let shape: String
                        let keyless_apps: Bool
                    }
                    let onState = try JSONDecoder().decode(SavedAccess.self, from: onBytes)
                    try #require(onState.shape == "closed" && onState.keyless_apps)
                    let onInventory = try await owner.success(["device", "keys", "list"])
                    let onKeysUnchanged = onInventory.stdoutBytes == inventory.stdoutBytes
                    try #require(onKeysUnchanged)
                    // Independently cold-start the enabled state, beyond the
                    // normal product-requested restart after the owner mutation.
                    try await agent.finish()
                    try await agent.start()
                    let coldOnPID = try await agent.actualPID()
                    try #require(coldOnPID != onPID)
                    try await owner.access(shape: "closed", role: "owner", keyless: true)
                    try await operatorKey.access(shape: "closed", role: "operator", keyless: true)
                    let coldOnBytes = try Data(contentsOf: state) == onBytes
                    try #require(coldOnBytes)
                    _ = try await owner.success(["device", "access", "keyless", "off"])
                    try await agent.restartAfterMutation()
                    let offPID = try await agent.actualPID()
                    try #require(offPID != coldOnPID)
                    try await owner.access(shape: "closed", role: "owner", display: true)
                    try await operatorKey.access(shape: "closed", role: "operator", display: true)
                    let offBytes = try Data(contentsOf: state)
                    let offState = try JSONDecoder().decode(SavedAccess.self, from: offBytes)
                    try #require(offState.shape == "closed" && !offState.keyless_apps)
                    let originalStateRecovered = offBytes == before
                    try #require(originalStateRecovered)
                    let offInventory = try await owner.success(["device", "keys", "list"])
                    let offKeysUnchanged = offInventory.stdoutBytes == inventory.stdoutBytes
                    try #require(offKeysUnchanged)
                    let finalFileMode =
                        try FileManager.default.attributesOfItem(atPath: state.path)[
                            .posixPermissions
                        ] as? NSNumber
                    try #require(finalFileMode?.intValue == 0o600)
                    try JSONSerialization.data(
                        withJSONObject: [
                            "savedStateCases": savedStateReceipts, "writeRefusals": refusals,
                            "configModeRestored": permissions, "refusalPID": beforePID,
                            "keylessOnPID": onPID, "coldKeylessOnPID": coldOnPID,
                            "keylessOffPID": offPID,
                            "onStatePersistedExactly": coldOnBytes,
                            "originalStateRecoveredWithKeylessOff": originalStateRecovered,
                            "finalInventoryUnchanged": offKeysUnchanged, "trustedFileMode": 0o600,
                            "ownerFingerprint": owner.identity.fingerprint,
                            "operatorFingerprint": operatorKey.identity.fingerprint,
                            "scope":
                                "Closed-only recovery; no successful reopening, wipe, enrollment or USB proof",
                        ],
                        options: [.sortedKeys]
                    ).write(to: artifacts.appendingPathComponent("auth-modes-a29-recovery.json"))
                    print(
                        "A29 owner storage refusal kept the same Closed PID; restored permissions and cold keyless on/off retained exact owners and metadata"
                    )

                }
            }
        #endif
    }

    #if os(Linux)
        private func expectKeyInputRefusal(
            owner: AuthModesComputer,
            agent: AuthModesOwnedAgent,
            arguments: [String],
            diagnostic: String,
            state: URL,
            expectedState: Data,
            expectedInventory: Data,
            stdin: Data? = nil
        ) async throws {
            for json in [false, true] {
                let stdout: Data
                let stderr: String
                let exit: Int
                if let stdin {
                    try AuthModesDirectCLI.requirePublic(stdin, Data())
                    let binary =
                        (WendyE2EEnvironment.cliBinDirectory ?? AuthModesFixture.root + "/go/bin")
                        + "/wendy"
                    let command = ["--json=" + String(json), "--device", owner.address] + arguments
                    (stdout, stderr, exit) = try await owner.cli.withProcess(
                        executable: owner.commandPrefix.first ?? binary,
                        arguments: owner.commandPrefix.isEmpty
                            ? command : Array(owner.commandPrefix.dropFirst()) + [binary] + command,
                        environment: AuthModesDirectCLI.privateEnvironment(
                            owner.cli,
                            configDirectory: owner.directory,
                            socketPath: owner.socketPath
                        ),
                        mode: .pipes,
                        timeoutSeconds: 20,
                        recording: .privateCommand
                    ) { process in
                        let deadline = ContinuousClock.now.advanced(by: .seconds(20))
                        try await process.write(Array(stdin), deadline: deadline)
                        try await process.closeStdin()
                        let ended = try await process.wait(deadline: deadline)
                        let out = Data(try await process.stdoutSnapshot())
                        let err = Data(try await process.stderrSnapshot())
                        try AuthModesDirectCLI.requirePublic(out, err)
                        try #require(!ended.timedOut && ended.signal == 0)
                        return (out, String(decoding: err, as: UTF8.self), Int(ended.code))
                    }
                    print("A10 stdin refusal json=\(json) exit=\(exit)")
                } else {
                    let output = try await owner.run(arguments, json: json)
                    stdout = output.stdoutBytes
                    stderr = output.stderr
                    exit = try #require(output.result.status.exitCode)
                }
                try #require(exit > 0)
                try #require(stdout.isEmpty)
                if json { _ = try AuthModesJSON.object(stderr) }
                let actual = WendyE2EShellResult.readableErrorText(stderr)
                let expectedDiagnostic = actual.range(of: diagnostic) != nil
                try #require(
                    expectedDiagnostic,
                    "Public key input must produce its expected actionable refusal"
                )
                let stateUnchanged = try Data(contentsOf: state) == expectedState
                try #require(stateUnchanged)
                let inventory = try await owner.success(["device", "keys", "list"])
                let inventoryUnchanged = inventory.stdoutBytes == expectedInventory
                try #require(inventoryUnchanged)
                try await owner.access(shape: "closed", role: "owner")
                try await agent.requireRunning()
            }
        }
    #endif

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
                    let historyViewer = try await AuthModesComputer.create(
                        cli: cli,
                        root: agent.root,
                        name: "stream-history-viewer",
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
                        commandTimeoutSeconds: 5,
                        historyViewer: historyViewer,
                        verifyTarget: { try await agent.requireRunning() },
                        afterRemoval: { try await agent.restartAfterMutation() }
                    )
                    try AuthModesDirectCLI.requireUnchanged(identity, at: operatorKey.identity.path)
                }
            }
        #endif
    }

}
