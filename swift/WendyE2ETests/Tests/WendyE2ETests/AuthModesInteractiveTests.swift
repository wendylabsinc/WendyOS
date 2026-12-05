import Foundation
import Testing
import WendyE2ETesting

#if os(Linux)
    import Glibc
#endif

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

    /// Requires externally verified VM custody plus this boot's virtual-input-only USB view.
    /// Both public branches stop before Wi-Fi, enrollment or any firmware write.
    @Test(
        .timeLimit(.minutes(3)),
        .enabled(
            if: ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_NO_USB_FIXTURE"] != nil,
            "Requires the verified private no-USB-passthrough guest descriptor"
        )
    )
    func `A28 Lite picker refuses close and reports no board without close`() async throws {
        #if os(Linux)
            struct NoUSBFixture: Decodable, Sendable {
                let disposable, noUSBPassthrough: Bool
                let bootID: String
                let uid: UInt32
            }
            let path = try #require(
                ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_NO_USB_FIXTURE"]
            )
            let fixture = try JSONDecoder().decode(
                NoUSBFixture.self,
                from: Data(contentsOf: URL(fileURLWithPath: path))
            )
            @Sendable func requireNoBoard() throws {
                try #require(fixture.disposable && fixture.noUSBPassthrough)
                try #require(geteuid() != 0 && geteuid() == fixture.uid)
                let boot = try String(
                    contentsOfFile: "/proc/sys/kernel/random/boot_id",
                    encoding: .utf8
                )
                .trimmingCharacters(in: .whitespacesAndNewlines)
                try #require(boot == fixture.bootID && UUID(uuidString: boot) != nil)
                let files = FileManager.default
                let bus = URL(fileURLWithPath: "/sys/bus/usb/devices")
                if files.fileExists(atPath: bus.path) {
                    for entry in try files.contentsOfDirectory(atPath: bus.path) {
                        let path = bus.appendingPathComponent(entry)
                        guard files.fileExists(atPath: path.appendingPathComponent("idVendor").path)
                        else { continue }
                        func field(_ name: String) throws -> String {
                            try String(
                                contentsOf: path.appendingPathComponent(name),
                                encoding: .utf8
                            )
                            .trimmingCharacters(in: .whitespacesAndNewlines)
                        }
                        let vendor = try field("idVendor")
                        let product = try field("idProduct")
                        let label = try field("product")
                        let kind = try field("bDeviceClass")
                        let rootHub =
                            vendor == "1d6b" && ["0002", "0003"].contains(product) && kind == "09"
                        let virtualInput =
                            vendor == "05ac" && kind == "00"
                            && ((product == "8105" && label == "Virtual USB Keyboard")
                                || (product == "8106" && label == "Virtual USB Digitizer"))
                        try #require(
                            rootHub || virtualInput,
                            "No-board fixture permits only verified virtual USB input and root hubs"
                        )
                    }
                }
                let serial = try files.contentsOfDirectory(atPath: "/sys/class/tty")
                try #require(!serial.contains { $0.hasPrefix("ttyUSB") || $0.hasPrefix("ttyACM") })
            }
            try requireNoBoard()
            try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
                let root = try AuthModesInstallerFixture.privateRoot()
                defer { AuthModesInstallerFixture.remove(root) }
                let owner = try await AuthModesComputer.create(
                    cli: cli,
                    root: root,
                    name: "lite-owner",
                    address: "unused"
                )
                let before = try Data(contentsOf: URL(fileURLWithPath: owner.identity.path))
                var observations = [[String: Any]]()
                var chosenBoardRow: String?
                for close in [true, false] {
                    try requireNoBoard()
                    var arguments = [
                        "os", "install", "--device-name", "auth-modes-inert", "--no-wifi",
                        "--pre-enroll=false",
                    ]
                    if close { arguments.append("--close") }
                    let result = try await AuthModesTerminal.call(
                        owner,
                        arguments: arguments,
                        prompt: "Select a device",
                        answer: [27, 91, 90],
                        target: "ESP32-C6",
                        seekTarget: true,
                        followingSelection: .init(
                            prompt: "Select your board model",
                            answer: [27, 91, 66],
                            target: "Generic ESP32-C6 board, 4MB flash",
                            seekTarget: true
                        )
                    )
                    try #require(
                        result.selectedTargets == ["ESP32-C6", "Generic ESP32-C6 board, 4MB flash"]
                    )
                    try #require(result.selectedRows.count == 2)
                    let boardRow = result.selectedRows[1].trimmingCharacters(
                        in: .whitespacesAndNewlines
                    )
                    try #require(!boardRow.isEmpty)
                    if let chosenBoardRow {
                        try #require(boardRow == chosenBoardRow)
                    } else {
                        chosenBoardRow = boardRow
                    }
                    try #require(result.exit.code != 0 && result.exit.signal == 0)
                    let ordinaryResult: Bool
                    if close {
                        ordinaryResult =
                            result.text.contains(
                                "--close is not supported for Wendy Lite installs: they write no config partition"
                            )
                            && result.text.contains(
                                "install without --close, then run 'wendy device access close'"
                            )
                            && result.text.contains(owner.identity.fingerprint)
                            && !result.text.contains("Scanning for ESP32 devices...")
                    } else {
                        ordinaryResult =
                            result.text.contains("Scanning for ESP32 devices...")
                            && result.text.contains("No ESP32 device detected.")
                            && result.text.contains("ESP32 not found: no ESP32 serial port found")
                            && !result.text.contains("--close is not supported")
                    }
                    try #require(
                        ordinaryResult,
                        "Real catalog choice must reach the exact safe Lite branch"
                    )
                    try #require(
                        !result.text.contains("WARNING:") && !result.text.contains("Flashing")
                    )
                    try AuthModesDirectCLI.requireUnchanged(before, at: owner.identity.path)
                    try #require(AuthModesDirectCLI.mode(owner.identity) == 0o600)
                    try requireNoBoard()
                    observations.append([
                        "close": close, "selectedTargets": result.selectedTargets,
                        "selectedRows": result.selectedRows, "exit": result.exit.code,
                        "ownerFingerprint": owner.identity.fingerprint,
                        "ownerMode": try AuthModesDirectCLI.mode(owner.identity),
                    ])
                    let artifacts = URL(
                        fileURLWithPath: try WendyE2ERecorder(
                            filePath: #filePath,
                            function: #function,
                            line: #line
                        ).testDirectoryPath
                    )
                    try JSONSerialization.data(withJSONObject: observations, options: [.sortedKeys])
                        .write(
                            to: artifacts.appendingPathComponent("auth-modes-lite-no-board.json")
                        )
                    print(
                        "A28 real Lite board selection close=\(close) normalExit=\(result.exit.code); owner unchanged; only verified virtual USB devices and no serial board"
                    )
                }
            }
        #endif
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
