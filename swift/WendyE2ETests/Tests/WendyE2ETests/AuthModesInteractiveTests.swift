import Foundation
import Testing
import WendyE2ETesting

private let authModesOwnedInteractiveEnabled: Bool = {
    #if os(Linux)
        WendyE2EMachine.cli.isLocal
            && ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_DISPOSABLE_AGENT"]
                == "true"
            && ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_INTERACTIVE"] == "true"
    #else
        false
    #endif
}()

@Suite(
    .serialized,
    .enabled(
        if: authModesOwnedInteractiveEnabled,
        "Opt-in picker/catalog on a disposable Linux guest without physical USB targets"
    )
)
struct AuthModesInteractiveTests {
    /** Printed installation commands are inspected, never executed. Selecting
     either desktop requires observing its active row before sending Enter. */
    @Test(.timeLimit(.minutes(3)))
    func `A28 native desktop picker prints platform instructions and refuses close`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            let root = try AuthModesInstallerFixture.privateRoot()
            defer { AuthModesInstallerFixture.remove(root) }
            let owner = try await AuthModesComputer.create(
                cli: cli,
                root: root,
                name: "desktop-owner",
                address: "unused"
            )
            let before = try Data(contentsOf: URL(fileURLWithPath: owner.identity.path))
            try await Self.desktopRoutes(owner, identity: before)
        }
    }

    /** Explicit terminal Yes establishes only this owned local key as owner.
     Cleanup disposes the private Closed Agent rather than reopening it. */
    @Test(
        .timeLimit(.minutes(3)),
        .enabled(if: WendyE2EMachine.agent.isLocal, "Requires the local disposable Agent binary")
    )
    func `A04 native terminal consent closes only the owned Agent`() async throws {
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
                        name: "consenting-owner",
                        address: agent.address
                    )
                    let before = try Data(contentsOf: URL(fileURLWithPath: owner.identity.path))
                    // The historical --interactive journey uses this same
                    // legitimate identity for both desktop choices and close.
                    try await Self.desktopRoutes(owner, identity: before)
                    try await agent.start()
                    try await owner.access(shape: "open")
                    do {
                        let refused = try await AuthModesTerminal.call(
                            owner,
                            arguments: ["device", "access", "close"],
                            prompt: #"\[y/N\]|\(y/n\)"#,
                            answer: [110, 13],
                            device: true,
                            timeoutSeconds: 8
                        )
                        let declined =
                            refused.exit.isSuccess
                            && refused.text.contains("Aborted; nothing was changed.")
                            && !refused.text.contains("Closed. This computer's key")
                        #expect(declined, "Terminal No must leave the owned Agent unchanged")
                        #expect(
                            !FileManager.default.fileExists(
                                atPath: agent.config.appendingPathComponent("trusted-keys.json")
                                    .path
                            )
                        )
                        try await agent.requireRunning()
                        try await owner.access(shape: "open")
                        try AuthModesDirectCLI.requireUnchanged(before, at: owner.identity.path)
                    }
                    let result = try await AuthModesTerminal.call(
                        owner,
                        arguments: ["device", "access", "close"],
                        prompt: #"\[y/N\]|\(y/n\)"#,
                        answer: [121, 13],
                        device: true
                    )
                    let consentSucceeded =
                        result.exit.isSuccess && result.text.contains("Closed. This computer's key")
                        && result.text.contains(owner.identity.fingerprint)
                    try #require(consentSucceeded)
                    try await agent.restartAfterMutation()
                    try await owner.access(shape: "closed", role: "owner", display: true)
                    let closingOwner = try await owner.keys()
                    try #require(closingOwner.count == 1)
                    try #require(closingOwner[0].fingerprint == owner.identity.fingerprint)
                    try #require(closingOwner[0].role == "owner")
                    try #require(closingOwner[0].thisComputer == true)
                    let continuity: [String: Any] = [
                        "scope":
                            "four desktop picker routes then terminal consent on one owned identity",
                        "ownerFingerprint": owner.identity.fingerprint,
                        "desktopIdentityBytesUnchanged": true,
                        "terminalCloseAnnouncedSameFingerprint": true,
                        "closedOwnerConfirmed": true,
                        "successfulReopen": false,
                    ]
                    try JSONSerialization.data(withJSONObject: continuity, options: [.sortedKeys])
                        .write(
                            to: artifacts.appendingPathComponent(
                                "auth-modes-interactive-continuity.json"
                            )
                        )
                    // Preserve the Go terminal-decline case's three valid
                    // starting states and original eight-second hard watchdog.
                    // A Closed -> Open request is explicitly declined, never run.
                    func decline(_ arguments: [String]) async throws {
                        let state = agent.config.appendingPathComponent("trusted-keys.json")
                        let saved = try Data(contentsOf: state)
                        let keys = try await owner.keys()
                        let refused = try await AuthModesTerminal.call(
                            owner,
                            arguments: arguments,
                            prompt: #"\[y/N\]|\(y/n\)"#,
                            answer: [110, 13],
                            device: true,
                            timeoutSeconds: 8
                        )
                        let aborted =
                            refused.exit.isSuccess
                            && refused.text.contains("Aborted; nothing was changed.")
                        #expect(aborted, "Explicit terminal No must return a successful abort")
                        let unchanged = try Data(contentsOf: state) == saved
                        #expect(unchanged, "Decline must preserve complete ownership bytes")
                        #expect(try await owner.keys() == keys)
                        try await agent.requireRunning()
                        try await owner.access(shape: "closed", role: "owner")
                        try AuthModesDirectCLI.requireUnchanged(before, at: owner.identity.path)
                    }
                    try await decline(["device", "access", "open"])
                    let viewer = try await AuthModesComputer.create(
                        cli: cli,
                        root: agent.root,
                        name: "consent-viewer",
                        address: agent.address
                    )
                    _ = try await owner.success([
                        "device", "keys", "add", viewer.publicExport.path,
                        "--role", "viewer", "--label", viewer.name,
                    ])
                    try await viewer.access(shape: "closed", role: "viewer")
                    try await decline(["device", "keys", "remove", viewer.identity.fingerprint])
                    try await viewer.access(shape: "closed", role: "viewer")
                    try AuthModesDirectCLI.requireUnchanged(before, at: owner.identity.path)
                }
            }
        #endif
    }

    private static func desktopRoutes(_ owner: AuthModesComputer, identity: Data) async throws {
        for (target, machine, navigation) in [
            ("Linux Desktop", "Linux machine", [UInt8](arrayLiteral: 27, 91, 70)),
            ("Headless Mac", "Mac", [UInt8](arrayLiteral: 9)),
        ] {
            for close in [false, true] {
                var arguments = [
                    "install", "--device-name", "auth-modes-inert", "--no-wifi",
                    "--pre-enroll=false",
                ]
                if close { arguments.append("--close") }
                let result = try await AuthModesTerminal.call(
                    owner,
                    arguments: arguments,
                    prompt: "Select a device",
                    answer: navigation,
                    target: target
                )
                try #require(result.text.contains(target))
                let contract: Bool
                if close {
                    contract =
                        result.exit.code != 0
                        && result.text.contains(
                            "--close is not supported for " + machine + " installs"
                        )
                        && result.text.contains(
                            "install without --close, then run 'wendy device access close'"
                        )
                } else {
                    let command = "curl -fsSL https://install.wendy.dev/agent.sh | bash"
                    let platform =
                        machine == "Linux machine"
                        ? result.text.contains(command + " -s -- --network-access network")
                        : result.text.contains(command)
                            && !result.text.contains("--network-access network")
                            && result.text.contains(
                                "When Wendy Agent first opens, choose Allow Other Devices"
                            )
                            && result.text.contains("Allow Access from Other Devices")
                    contract =
                        result.exit.isSuccess && platform
                        && result.text.contains("Install wendy-agent on your " + machine + ":")
                }
                try #require(
                    contract,
                    "Selected desktop must retain its platform-specific public contract"
                )
                try AuthModesDirectCLI.requireUnchanged(identity, at: owner.identity.path)
                try #require(AuthModesDirectCLI.mode(owner.identity) == 0o600)
            }
        }
    }
}
