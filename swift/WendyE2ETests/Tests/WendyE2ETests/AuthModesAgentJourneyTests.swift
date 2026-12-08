import Foundation
import Testing
import WendyE2ETesting

#if os(Linux)
    import Glibc
#endif

private let authModesAgentJourneySupported: Bool = {
    #if os(Linux)
        return WendyE2EMachine.cli.isLocal && WendyE2EMachine.agent.isLocal
            && (ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_DISPOSABLE_AGENT"]
                == "true"
                || ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_SEED"] == "true"
                || ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_SUDO_FIXTURE"] != nil
                || ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_NAMESPACE_FIXTURE"]
                    != nil)
    #else
        return false
    #endif
}()

@Suite(
    .serialized,
    .enabled(
        if: authModesAgentJourneySupported,
        "Opt-in production Agent lifecycle on a disposable Linux guest"
    )
)
struct `'Auth Modes production Agent journey'` {
    @Test(
        .enabled(
            if: ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_SUDO_FIXTURE"] != nil
        )
    )
    func `A01 true sudo preserves the invoking users identity and refuses root creation`()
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
                let fixture = try AuthModesSudoFixture(cli: cli, artifacts: artifacts)
                var failure: (any Error)?
                do {
                    try await fixture.prepare()
                    _ = try await fixture.call(
                        ["--json", "auth", "local-key", "show"],
                        elevated: true,
                        exit: 1,
                        refusal: "run wendy without sudo"
                    )
                    let install = [
                        "--json=false", "install", "--close", "--device-name", "auth-modes-sudo",
                        "--no-wifi", "--storage", "unsupported-storage",
                    ]
                    _ = try await fixture.call(
                        install,
                        elevated: true,
                        exit: 1,
                        refusal: "--close needs this computer's local key"
                    )
                    let absent = try await fixture.inspect()
                    try #require(absent.isEmpty)
                    let publicOutput = try await fixture.call(
                        ["--json", "auth", "local-key", "show"],
                        elevated: false,
                        exit: 0
                    )
                    let publicIdentity = try #require(
                        AuthModesJSON.object(publicOutput) as? [String: Any]
                    )
                    let original = try await fixture.inspect()
                    let descriptor = await fixture.descriptor
                    let key = descriptor.invokingHome + "/.wendy/local-operator-key.pem"
                    let rootKey = descriptor.rootHome + "/.wendy/local-operator-key.pem"
                    let saved = try #require(original[key])
                    try #require(
                        publicIdentity["path"] as? String == key && saved.uid == UInt64(geteuid())
                            && saved.mode == 0o600 && original[rootKey] == nil
                    )
                    let underSudo = try await fixture.call(
                        ["--json", "auth", "local-key", "show"],
                        elevated: true,
                        exit: 0
                    )
                    let identical =
                        try JSONSerialization.data(
                            withJSONObject: publicIdentity,
                            options: [.sortedKeys]
                        )
                        == JSONSerialization.data(
                            withJSONObject: AuthModesJSON.object(underSudo),
                            options: [.sortedKeys]
                        )
                    try #require(identical)
                    let announced = try await fixture.call(
                        install,
                        elevated: true,
                        exit: 1,
                        refusal: "invalid --storage \"unsupported-storage\""
                    )
                    let fingerprint = try #require(publicIdentity["fingerprint"] as? String)
                    try #require(
                        announced.contains(
                            "The device will start Closed; its owner is this computer's local key "
                                + fingerprint + "."
                        )
                    )
                    let after = try await fixture.inspect()
                    try #require(after[key] == saved && after[rootKey] == nil)
                } catch { failure = error }
                do { try await fixture.cleanup() } catch {
                    if failure == nil {
                        failure = error
                    } else {
                        Issue.record(error, "Sudo identity cleanup also failed")
                    }
                }
                if let failure { throw failure }
            }
        #else
            try #require(Bool(false), "Actual sudo identity fixture requires Linux")
        #endif
    }

    @Test(
        .enabled(
            if: ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_SUDO_FIXTURE"] != nil
        )
    )
    func `A27 actual sudo retains an explicitly pinned disposable profile`() async throws {
        #if os(Linux)
            let artifacts = URL(
                fileURLWithPath: try WendyE2ERecorder(
                    filePath: #filePath,
                    function: #function,
                    line: #line
                ).testDirectoryPath
            )
            try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
                let fixture = try AuthModesSudoFixture(cli: cli, artifacts: artifacts)
                var failure: (any Error)?
                do {
                    try await fixture.prepare()
                    let profile = try await fixture.createProfile()
                    let ordinary = try await fixture.call(
                        ["--json", "auth", "local-key", "show"],
                        elevated: false,
                        exit: 0,
                        configDirectory: profile
                    )
                    let identity = try #require(AuthModesJSON.object(ordinary) as? [String: Any])
                    let path = profile + "/local-operator-key.pem"
                    let before = try await fixture.inspect()
                    let saved = try #require(before[path])
                    try #require(
                        identity["path"] as? String == path && saved.uid == UInt64(geteuid())
                            && saved.mode == 0o600 && before.count == 1
                    )
                    let elevated = try await fixture.call(
                        ["--json", "auth", "local-key", "show"],
                        elevated: true,
                        exit: 0,
                        configDirectory: profile
                    )
                    let sameJSON =
                        try JSONSerialization.data(withJSONObject: identity, options: [.sortedKeys])
                        == JSONSerialization.data(
                            withJSONObject: AuthModesJSON.object(elevated),
                            options: [.sortedKeys]
                        )
                    try #require(sameJSON)
                    let after = try await fixture.inspect()
                    try #require(after == before)
                } catch { failure = error }
                do { try await fixture.cleanup() } catch {
                    if failure == nil {
                        failure = error
                    } else {
                        Issue.record(error, "Pinned profile cleanup also failed")
                    }
                }
                if let failure { throw failure }
            }
        #else
            try #require(Bool(false), "Actual sudo identity fixture requires Linux")
        #endif
    }

    @Test(
        .enabled(
            if: ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_NAMESPACE_FIXTURE"] != nil
        )
    )
    func `A25 offline Enrolled startup retains dormant keys across six Cloud managed refusals`()
        async throws
    {
        try await runJourney(
            arguments: ["--offline-enrolled", "--namespace-fixture"],
            fixtureEnvironment: "WENDY_E2E_AUTH_MODES_NAMESPACE_FIXTURE",
            expected: "Offline Enrolled startup and six Cloud-managed refusals",
            filePath: #filePath,
            function: #function,
            line: #line
        )
    }

    @Test(
        .enabled(
            if: ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_LAN_FIXTURE"] != nil
        )
    )
    func `A20 observes private LAN discovery local socket status and the real remote contact PID`()
        async throws
    {
        #if os(Linux)
            do {
                try #require(WendyE2EEnvironment.isolation != .none)
                let requested = ProcessInfo.processInfo.environment["WENDY_E2E_AGENT_BIN_DIR"]
                let directory = try #require(requested)
                let binary = URL(fileURLWithPath: directory + "/wendy-agent")
                try #require(FileManager.default.isExecutableFile(atPath: binary.path))
                let artifacts = URL(
                    fileURLWithPath: try WendyE2ERecorder(
                        filePath: #filePath,
                        function: #function,
                        line: #line
                    ).testDirectoryPath
                )
                try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
                    let fixture = try AuthModesLANFixture(artifacts: artifacts)
                    var agent: AuthModesOwnedAgent?
                    var failure: (any Error)?
                    do {
                        try await fixture.verifyClient(cli)
                        let owned = try AuthModesOwnedAgent(
                            cli: cli,
                            artifacts: artifacts,
                            binary: binary,
                            lanScope: fixture.scope
                        )
                        agent = owned
                        try await owned.withCleanup { agent in
                            let owner = try await AuthModesComputer.create(
                                cli: cli,
                                root: agent.root,
                                name: "lan-owner",
                                address: agent.address,
                                prefix: fixture.scope.clientPrefix
                            )
                            let viewer = try await AuthModesComputer.create(
                                cli: cli,
                                root: agent.root,
                                name: "lan-viewer",
                                address: agent.address,
                                prefix: fixture.scope.clientPrefix
                            )
                            let local = try await AuthModesComputer.create(
                                cli: cli,
                                root: agent.root,
                                name: "socket-operator",
                                address: agent.address
                            ).scoped(socketPath: "/var/lib/wendy/agent-control/agent.sock")
                            try await agent.start()
                            let openPID = try await agent.actualPID()
                            try await owner.access(shape: "open", display: true)
                            let openXML = try fixture.advertisement()
                            let bootstrapPort = try #require(
                                Int(agent.address.split(separator: ":").last ?? "")
                            )
                            try #require(openXML.port == bootstrapPort)
                            try #require(openXML.txt["access"] == "open")
                            try #require(openXML.txt["tls"] == "false")
                            try #require(openXML.txt["principal"] == nil)
                            let publicationDeadline = ContinuousClock.now.advanced(by: .seconds(12))
                            var publicationObservations = [[String: Any]]()
                            var readyPublication: AuthModesDiscovery.AvahiService?
                            repeat {
                                try await agent.requireRunning()
                                try #require(try await agent.actualPID() == openPID)
                                let remaining = Int(
                                    ContinuousClock.now.duration(to: publicationDeadline).components
                                        .seconds
                                )
                                try #require(
                                    remaining > 0,
                                    "Agent-authored service did not propagate within 12 seconds"
                                )
                                let observed = try await fixture.resolve(
                                    cli,
                                    timeoutSeconds: remaining
                                )
                                try await agent.requireRunning()
                                let agentRecord =
                                    observed.port == openXML.port && observed.txt == openXML.txt
                                let initialRecord =
                                    observed.port == fixture.initialAdvertisement.port
                                    && observed.txt == fixture.initialAdvertisement.txt
                                var receipt: [String: Any] = [
                                    "instance": observed.instance, "host": observed.host,
                                    "address": observed.address, "interface": observed.interface,
                                    "port": observed.port, "AgentPID": openPID, "AgentAlive": true,
                                    "matchesPackagedInitial": initialRecord,
                                    "matchesAgentWritten": agentRecord,
                                    "txtFieldNames": observed.txt.keys.sorted(),
                                ]
                                if agentRecord || initialRecord { receipt["txt"] = observed.txt }
                                publicationObservations.append(receipt)
                                try JSONSerialization.data(
                                    withJSONObject: publicationObservations,
                                    options: [.sortedKeys]
                                )
                                .write(
                                    to: artifacts.appendingPathComponent(
                                        "auth-modes-open-publication.json"
                                    )
                                )
                                try #require(
                                    agentRecord || initialRecord,
                                    "Unexpected service fields cannot be treated as propagation"
                                )
                                if agentRecord {
                                    readyPublication = observed
                                    break
                                }
                                try await Task.sleep(for: .milliseconds(100))
                            } while ContinuousClock.now < publicationDeadline
                            let openResolved = try #require(
                                readyPublication,
                                "No matching Agent-written SRV and TXT before deadline"
                            )
                            try #require(openResolved.port == bootstrapPort)
                            try #require(
                                openResolved.host == fixture.scope.nativeInstance + ".local"
                            )
                            try #require(openResolved.txt == openXML.txt)
                            let openName = AuthModesLANFixture.displayName(openResolved)
                            let openJSONCache = owner.directory.appendingPathComponent(
                                "devices.json"
                            )
                            try #require(
                                !FileManager.default.fileExists(atPath: openJSONCache.path)
                            )
                            let openJSON = try await fixture.discover(owner, matching: openResolved)
                            try #require(
                                openJSON.row.access == "open" && openJSON.row.isMTLS != true
                            )
                            let openBrowser = try await AuthModesComputer.create(
                                cli: cli,
                                root: agent.root,
                                name: "open-browser",
                                address: agent.address,
                                prefix: fixture.scope.clientPrefix
                            )
                            let openBrowserCache = openBrowser.directory.appendingPathComponent(
                                "devices.json"
                            )
                            try #require(
                                !FileManager.default.fileExists(atPath: openBrowserCache.path)
                            )
                            let openView = try await AuthModesTerminal.call(
                                openBrowser,
                                arguments: ["discover", "--type", "lan", "--timeout", "5s"],
                                prompt: "Scanning for WendyOS devices|" + openName,
                                answer: []
                            )
                            try #require(openView.exit.isSuccess)
                            let openDisplay = try AuthModesDiscovery.deviceDisplay(
                                openView.text,
                                service: openName,
                                address: openResolved.address
                            )
                            try #require(openDisplay == .unprovisioned)
                            try await owner.access(shape: "open", display: true)
                            try await agent.requireRunning()
                            try #require(try await agent.actualPID() == openPID)
                            let afterOpenView = try fixture.advertisement()
                            try #require(afterOpenView == openXML)
                            _ = try await owner.success(["device", "access", "close", "--yes"])
                            try await agent.restartAfterMutation()
                            try await owner.access(shape: "closed", role: "owner", display: true)
                            _ = try await owner.success([
                                "device", "keys", "add", viewer.publicExport.path, "--role",
                                "viewer", "--label", viewer.name,
                            ])
                            try await agent.finish()
                            try await agent.start()
                            let actualPID = try await agent.actualPID()
                            try await local.access(shape: "closed", role: "operator", display: true)
                            let socket = try FileManager.default.attributesOfItem(
                                atPath: "/var/lib/wendy/agent-control/agent.sock"
                            )
                            try #require(socket[.type] as? FileAttributeType == .typeSocket)
                            try #require(
                                (socket[.posixPermissions] as? NSNumber)?.intValue == 0o660
                            )
                            try #require(try fixture.marker() != actualPID)
                            try await viewer.access(shape: "closed", role: "viewer", display: true)
                            let info = try await viewer.success(["device", "info"])
                            struct Info: Decodable { let version: String }
                            let version = try JSONDecoder().decode(
                                Info.self,
                                from: info.stdoutBytes
                            ).version
                            try #require(!version.isEmpty)
                            let observedMarker = try fixture.marker()
                            let marker = try #require(observedMarker)
                            try #require(marker == actualPID)
                            let replay = try await viewer.success(
                                ["device", "logs", "--no-follow", "--tail", "100"],
                                json: false,
                                stderr: "Requesting up to 100 recent log batches from the device.\n"
                            )
                            let fresh = replay.stdout.split(whereSeparator: \.isNewline).contains {
                                $0.contains(viewer.identity.fingerprint)
                                    && $0.contains("key added as viewer")
                            }
                            try #require(fresh)
                            let xml = try fixture.advertisement()
                            let port = try #require(
                                Int(agent.address.split(separator: ":").last ?? "")
                            )
                            try #require(
                                xml.port == port && xml.txt["access"] == "closed"
                                    && xml.txt["tls"] == "false"
                            )
                            let resolved = try await fixture.resolve(cli)
                            try #require(
                                resolved.port == xml.port
                                    && resolved.host == fixture.scope.nativeInstance + ".local"
                            )
                            try #require(resolved.txt == xml.txt)
                            let displayName = AuthModesLANFixture.displayName(resolved)
                            let closedJSON = try await fixture.discover(viewer, matching: resolved)
                            try #require(closedJSON.row.access == "closed")
                            let browser = try await AuthModesComputer.create(
                                cli: cli,
                                root: agent.root,
                                name: "fresh-browser",
                                address: agent.address,
                                prefix: fixture.scope.clientPrefix
                            )
                            try #require(
                                !FileManager.default.fileExists(
                                    atPath: browser.directory.appendingPathComponent(
                                        "known_devices.json"
                                    ).path
                                )
                            )
                            let cachePath = browser.directory.appendingPathComponent("devices.json")
                            try #require(!FileManager.default.fileExists(atPath: cachePath.path))
                            _ = try await owner.success([
                                "device", "keys", "add", browser.publicExport.path, "--role",
                                "viewer", "--label", browser.name,
                            ])
                            let cold = try await AuthModesTerminal.call(
                                browser,
                                arguments: ["discover", "--type", "lan", "--timeout", "5s"],
                                prompt: "Scanning for WendyOS devices|Closed",
                                answer: []
                            )
                            try #require(cold.exit.isSuccess)
                            let coldDisplay = try AuthModesDiscovery.deviceDisplay(
                                cold.text,
                                service: displayName,
                                address: resolved.address
                            )
                            try #require(coldDisplay == .closed)
                            try await browser.access(shape: "closed", role: "viewer")
                            struct CacheEntry: Decodable {
                                let hostname, ip, displayName: String
                                let port: Int
                            }
                            struct Cache: Decodable {
                                let version: Int
                                let devices: [CacheEntry]
                            }
                            let cacheBytes = try Data(contentsOf: cachePath)
                            _ = try AuthModesJSON.object(
                                String(decoding: cacheBytes, as: UTF8.self)
                            )
                            let cache = try JSONDecoder().decode(Cache.self, from: cacheBytes)
                            try #require(cache.version == 1 && cache.devices.count == 1)
                            let cached = cache.devices[0]
                            try #require(
                                cached.hostname == resolved.host && cached.ip == resolved.address
                                    && cached.displayName == displayName
                                    && cached.port == resolved.port
                            )
                            let state = agent.config.appendingPathComponent("trusted-keys.json")
                            let saved = try Data(contentsOf: state)
                            let keys = try await owner.success(["device", "keys", "list"])
                            let warm = try await AuthModesTerminal.call(
                                browser,
                                arguments: ["discover", "--type", "lan", "--timeout", "5s"],
                                prompt: "Scanning for WendyOS devices|" + displayName,
                                answer: []
                            )
                            try #require(warm.exit.isSuccess)
                            try await browser.access(shape: "closed", role: "viewer")
                            try await agent.requireRunning()
                            let unchanged = try Data(contentsOf: state) == saved
                            try #require(unchanged)
                            let retained = try await owner.success(["device", "keys", "list"])
                            let unchangedInventory = retained.stdoutBytes == keys.stdoutBytes
                            try #require(unchangedInventory)
                            let afterXML = try fixture.advertisement()
                            try #require(afterXML == xml)
                            try #require(try fixture.marker() == actualPID)
                            let warmDisplay = try AuthModesDiscovery.deviceDisplay(
                                warm.text,
                                service: displayName,
                                address: resolved.address
                            )
                            try JSONSerialization.data(
                                withJSONObject: [
                                    "publication":
                                        "ordinary native Avahi service in private rootfs",
                                    "firstViewOpen": [
                                        "AgentPID": openPID,
                                        "observedInstance": openResolved.instance,
                                        "observedServer": openResolved.host,
                                        "observedAddress": openResolved.address,
                                        "observedInterface": openResolved.interface,
                                        "observedPort": openResolved.port,
                                        "observedTXT": openResolved.txt,
                                        "agentAuthoredAccess": openXML.txt["access"] ?? "",
                                        "agentAuthoredTLS": openXML.txt["tls"] ?? "",
                                        "agentAuthoredPort": openXML.port,
                                        "publicDisplayName": openName,
                                        "JSONAttempts": openJSON.attempts,
                                        "freshHumanUnprovisioned": openDisplay == .unprovisioned,
                                        "afterViewAgentAuthoredAccess": afterOpenView.txt["access"]
                                            ?? "",
                                    ],
                                    "browserCache": [
                                        "hostname": cached.hostname, "ip": cached.ip,
                                        "displayName": cached.displayName, "port": cached.port,
                                    ],
                                    "observedInstance": resolved.instance,
                                    "observedServer": resolved.host,
                                    "observedAddress": resolved.address,
                                    "observedInterface": resolved.interface,
                                    "observedPort": resolved.port, "observedTXT": resolved.txt,
                                    "publicDisplayName": displayName,
                                    "agentAuthoredAccess": xml.txt["access"] ?? "",
                                    "agentAuthoredTLS": xml.txt["tls"] ?? "",
                                    "agentAuthoredPort": xml.port, "AgentPID": actualPID,
                                    "markerPID": marker, "JSONAttempts": closedJSON.attempts,
                                    "coldClosed": coldDisplay == .closed,
                                    "warmClosed": warmDisplay == .closed,
                                    "browserFingerprint": browser.identity.fingerprint,
                                ],
                                options: [.sortedKeys]
                            ).write(
                                to: artifacts.appendingPathComponent("auth-modes-lan-result.json")
                            )
                            withKnownIssue(
                                "[WDY-4450 — Repeated LAN discovery drops the Closed marker for a trusted device](https://linear.app/wendylabsinc/issue/WDY-4450/repeated-lan-discovery-drops-the-closed-marker-for-a-trusted-device)"
                            ) {
                                #expect(warmDisplay == .closed)
                            }
                        }
                    } catch { failure = error }
                    let pids = await agent?.observedPIDs() ?? []
                    do { try fixture.cleanup(pids: pids) } catch {
                        if failure == nil {
                            failure = error
                        } else {
                            Issue.record(error, "LAN namespace cleanup also failed")
                        }
                    }
                    if let failure { throw failure }
                }
            }
        #else
            try #require(Bool(false), "Private LAN discovery requires Linux")
        #endif
    }

    /// A30 config-partition consumption and persistence on a disposable Linux guest.
    /// This does not install an image or exercise any assisted USB first-boot route.
    @Test(
        .timeLimit(.minutes(5)),
        .enabled(if: ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_SEED"] == "true")
    )
    func `A30 consumes the owner seed and persists ordinary ownership across cold starts`()
        async throws
    {
        #if os(Linux)
            try #require(WendyE2EEnvironment.isolation != .none)
            let requestedDirectory = ProcessInfo.processInfo.environment["WENDY_E2E_AGENT_BIN_DIR"]
            let directory = try #require(requestedDirectory)
            let binary = URL(fileURLWithPath: directory + "/wendy-agent")
            try #require(
                FileManager.default.isExecutableFile(atPath: binary.path),
                "Requested production Agent binary is missing or nonexecutable"
            )
            let artifacts = URL(
                fileURLWithPath: try WendyE2ERecorder(
                    filePath: #filePath,
                    function: #function,
                    line: #line
                ).testDirectoryPath
            )
            try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
                let seedFixture = try AuthModesSeedFixture(artifacts: artifacts)
                let agent = try AuthModesOwnedAgent(
                    cli: cli,
                    artifacts: artifacts,
                    binary: binary
                )
                var failure: (any Error)?
                do {
                    try await agent.withCleanup { agent in
                        let owner = try await AuthModesComputer.create(
                            cli: cli,
                            root: agent.root,
                            name: "seed-owner",
                            address: agent.address
                        )
                        let operatorKey = try await AuthModesComputer.create(
                            cli: cli,
                            root: agent.root,
                            name: "seed-operator",
                            address: agent.address
                        )
                        let nextInstaller = try await AuthModesComputer.create(
                            cli: cli,
                            root: agent.root,
                            name: "seed-next-installer",
                            address: agent.address
                        )
                        try #require(
                            nextInstaller.identity.fingerprint != owner.identity.fingerprint
                                && nextInstaller.identity.fingerprint
                                    != operatorKey.identity.fingerprint
                        )
                        let row: [String: Any] = [
                            "public_key": owner.identity.publicKey, "role": "owner",
                            "label": "A30 installer",
                            "added_at": ISO8601DateFormatter().string(from: Date()),
                            "added_by": "install",
                        ]
                        let object: [String: Any] = [
                            "shape": "closed", "keyless_apps": false, "keys": [row],
                        ]
                        let seed = try JSONSerialization.data(
                            withJSONObject: object,
                            options: [.sortedKeys]
                        )
                        try AuthModesDirectCLI.requirePublic(seed, Data())
                        try seed.write(
                            to: artifacts.appendingPathComponent("auth-modes-public-seed.json")
                        )
                        let state = agent.config.appendingPathComponent("trusted-keys.json")
                        let applied = agent.config.appendingPathComponent(
                            "trusted-keys.seed-applied"
                        )
                        var unknown = object
                        unknown["future"] = 1
                        let badSeeds: [(String, Data)] = [
                            ("truncated", Data(seed.prefix(seed.count / 2))),
                            ("BOM", Data([0xef, 0xbb, 0xbf]) + seed),
                            ("unknown field", try JSONSerialization.data(withJSONObject: unknown)),
                        ]
                        for (name, data) in badSeeds {
                            try await seedFixture.write(data)
                            try await agent.start()
                            let refusal = try await owner.refused(
                                ["device", "apps", "list"],
                                diagnostic: "does not trust this computer's key"
                            )
                            let exit = try #require(refusal.result.status.exitCode)
                            try #require(exit != 0)
                            try #require(refusal.stdoutBytes.isEmpty)
                            try await agent.requireUnusableStoreDiagnostic("seed")
                            let retained = try Data(contentsOf: seedFixture.source) == data
                            try #require(retained)
                            try #require(!FileManager.default.fileExists(atPath: state.path))
                            try #require(!FileManager.default.fileExists(atPath: applied.path))
                            print("A30 unusable seed retained protectively Closed: " + name)
                            try await agent.finish()
                        }
                        try await seedFixture.write(seed)
                        let expectedHash = try await seedFixture.hashSource(cli)
                        // Keep the normal policy file readable so startup reaches
                        // configpartition's install write, not networkaccess.Load.
                        let policy = agent.config.appendingPathComponent("network-access")
                        let originalPolicy = try Data(contentsOf: policy)
                        let localPolicy = originalPolicy == Data("local\n".utf8)
                        try #require(localPolicy)
                        let configAttributes = try FileManager.default.attributesOfItem(
                            atPath: agent.config.path
                        )
                        let configMode = try #require(
                            (configAttributes[.posixPermissions] as? NSNumber)?.intValue
                        )
                        var installFailure: [String: Any] = [:]
                        do {
                            try FileManager.default.setAttributes(
                                [.posixPermissions: 0o500],
                                ofItemAtPath: agent.config.path
                            )
                            defer {
                                do {
                                    try FileManager.default.setAttributes(
                                        [.posixPermissions: configMode],
                                        ofItemAtPath: agent.config.path
                                    )
                                } catch {
                                    Issue.record(
                                        error,
                                        "Seed destination permissions could not be restored"
                                    )
                                }
                            }
                            try await agent.start()
                            let failurePID = try await agent.actualPID()
                            let refusal = try await owner.refused(
                                ["device", "apps", "list"],
                                diagnostic: "does not trust this computer's key"
                            )
                            try #require(refusal.stdoutBytes.isEmpty)
                            _ = try AuthModesJSON.object(refusal.stderr)
                            let writeError = try await agent.requireSeedInstallationWriteError()
                            let retained = try Data(contentsOf: seedFixture.source) == seed
                            try #require(retained)
                            let retainedHash = try await seedFixture.hashSource(cli)
                            try #require(retainedHash == expectedHash)
                            let samePolicy = try Data(contentsOf: policy) == originalPolicy
                            try #require(samePolicy)
                            try #require(!FileManager.default.fileExists(atPath: state.path))
                            try #require(!FileManager.default.fileExists(atPath: applied.path))
                            let stillLive = try await agent.actualPID()
                            try #require(stillLive == failurePID)
                            installFailure = [
                                "PID": failurePID, "sameLivePID": true,
                                "diagnostic": writeError,
                                "sourceBytesRetained": retained, "sourceSHA256": retainedHash,
                                "stateAbsent": true, "appliedMarkerAbsent": true,
                                "localNetworkPolicyUnchanged": samePolicy, "configMode": 0o500,
                            ]
                        }
                        let restoredConfigMode =
                            try FileManager.default.attributesOfItem(atPath: agent.config.path)[
                                .posixPermissions
                            ] as? NSNumber
                        try #require(restoredConfigMode?.intValue == configMode)
                        let pendingOriginal = try Data(contentsOf: seedFixture.source) == seed
                        try #require(pendingOriginal)
                        try await agent.finish()
                        try await agent.start()
                        try await owner.access(shape: "closed", role: "owner", display: true)
                        let copiedExactly = try Data(contentsOf: state) == seed
                        try #require(copiedExactly)
                        for file in [state, applied] {
                            let mode =
                                try FileManager.default.attributesOfItem(atPath: file.path)[
                                    .posixPermissions
                                ] as? NSNumber
                            try #require(mode?.intValue == 0o600)
                        }
                        let actualHash = try String(contentsOf: applied, encoding: .utf8)
                        try #require(actualHash == expectedHash)
                        try #require(
                            !FileManager.default.fileExists(atPath: seedFixture.source.path)
                        )
                        let keys = try await owner.keys()
                        try #require(keys.count == 1)
                        try #require(keys[0].fingerprint == owner.identity.fingerprint)
                        try #require(keys[0].role == "owner")
                        try #require(keys[0].label == "A30 installer")
                        try #require(keys[0].addedBy == "install")
                        try #require(keys[0].thisComputer == true)
                        try await agent.finish()
                        try await agent.start()
                        try await owner.access(shape: "closed", role: "owner")
                        let coldEqual = try Data(contentsOf: state) == seed
                        try #require(coldEqual)
                        try #require(
                            !FileManager.default.fileExists(atPath: seedFixture.source.path)
                        )
                        _ = try await owner.success([
                            "device", "keys", "add", operatorKey.publicExport.path,
                            "--role", "operator", "--label", "A30 operator",
                        ])
                        let persisted = try Data(contentsOf: state)
                        let inventory = try await owner.success(["device", "keys", "list"])
                        try await agent.finish()
                        var pendingRow = row
                        pendingRow["label"] = "A30 pending install"
                        var pendingObject = object
                        pendingObject["keys"] = [pendingRow]
                        let pending = try JSONSerialization.data(
                            withJSONObject: pendingObject,
                            options: [.sortedKeys]
                        )
                        try await seedFixture.write(pending)
                        try await agent.start()
                        try await operatorKey.access(
                            shape: "closed",
                            role: "operator",
                            display: true
                        )
                        try await owner.access(shape: "closed", role: "owner")
                        let pendingPreservedState = try Data(contentsOf: state) == persisted
                        try #require(pendingPreservedState)
                        let after = try await owner.success(["device", "keys", "list"])
                        let pendingPreservedInventory = after.stdoutBytes == inventory.stdoutBytes
                        try #require(pendingPreservedInventory)
                        try #require(
                            !FileManager.default.fileExists(atPath: seedFixture.source.path)
                        )
                        let retainedHash = try String(contentsOf: applied, encoding: .utf8)
                        try #require(retainedHash == expectedHash)
                        // A distinct legitimate installer's pending seed also
                        // cannot replace the owners already saved on this target.
                        try await agent.finish()
                        var otherRow = row
                        otherRow["public_key"] = nextInstaller.identity.publicKey
                        otherRow["label"] = "A30 next installer"
                        var otherObject = object
                        otherObject["keys"] = [otherRow]
                        let otherSeed = try JSONSerialization.data(
                            withJSONObject: otherObject,
                            options: [.sortedKeys]
                        )
                        try await seedFixture.write(otherSeed)
                        let otherSeedHash = try await seedFixture.hashSource(cli)
                        try #require(otherSeedHash != expectedHash)
                        try await agent.start()
                        try await owner.access(shape: "closed", role: "owner")
                        try await operatorKey.access(shape: "closed", role: "operator")
                        _ = try await nextInstaller.refused(
                            ["device", "access"],
                            diagnostic: "does not trust this computer's key"
                        )
                        let differentSeedPreservedState = try Data(contentsOf: state) == persisted
                        try #require(differentSeedPreservedState)
                        let finalInventory = try await owner.success(["device", "keys", "list"])
                        let differentSeedPreservedInventory =
                            finalInventory.stdoutBytes == inventory.stdoutBytes
                        try #require(differentSeedPreservedInventory)
                        try #require(
                            !FileManager.default.fileExists(atPath: seedFixture.source.path)
                        )
                        let finalAppliedHash = try String(contentsOf: applied, encoding: .utf8)
                        try #require(finalAppliedHash == expectedHash)
                        let receipt: [String: Any] = [
                            "scope":
                                "Closed seed consumption in private /config tmpfs; no USB or reopen",
                            "seedSHA256": expectedHash,
                            "installationWriteFailure": installFailure,
                            "destinationModeRestored": configMode,
                            "differentPendingFingerprint": nextInstaller.identity.fingerprint,
                            "differentPendingSeedSHA256": otherSeedHash,
                            "differentPendingSourceRemoved": true,
                            "differentPendingPreservedState": differentSeedPreservedState,
                            "differentPendingPreservedInventory": differentSeedPreservedInventory,
                            "initialAppliedHashRetained": true,

                            "ownerFingerprint": owner.identity.fingerprint,
                            "badSeedsRetained": ["truncated", "BOM", "unknown field"],
                            "stateBytesEqualSeed": true, "stateMode": 0o600, "receiptMode": 0o600,
                            "sourceConsumed": true, "coldPersistence": true,
                            "pendingSeedPreservedRoleChanges": true,
                        ]
                        try JSONSerialization.data(withJSONObject: receipt, options: [.sortedKeys])
                            .write(
                                to: artifacts.appendingPathComponent("auth-modes-seed-result.json")
                            )
                        print(
                            "A30 Closed seed consumed once; exact bytes/hash/modes and cold owner/operator persistence verified"
                        )
                    }
                } catch { failure = error }
                // Always attempt exact-content seed cleanup, even if reap failed.
                do { try await seedFixture.cleanup() } catch {
                    if failure == nil {
                        failure = error
                    } else {
                        Issue.record(error, "Seed cleanup also failed")
                    }
                }
                if let failure { throw failure }
            }
        #endif
    }

    private func runJourney(
        arguments: [String],
        fixtureEnvironment: String? = nil,
        expected: String,
        filePath: String,
        function: String,
        line: Int
    ) async throws {
        try #require(WendyE2EEnvironment.isolation != .none)
        let directory = try #require(ProcessInfo.processInfo.environment["WENDY_E2E_AGENT_BIN_DIR"])
        try #require(
            FileManager.default.isExecutableFile(atPath: directory + "/wendy-agent"),
            "Requested production Agent binary is missing or nonexecutable"
        )
        var parameters = arguments
        if let fixtureEnvironment {
            parameters.append(try #require(ProcessInfo.processInfo.environment[fixtureEnvironment]))
        }
        let artifacts = try WendyE2ERecorder(filePath: filePath, function: function, line: line)
            .testDirectoryPath
        let script = AuthModesFixture.root + "/.github/ci-tests/auth-modes/agent_journey.py"
        parameters += ["--agent", directory + "/wendy-agent", "--artifacts", artifacts]
        let command =
            (["python3", script] + parameters).map(AuthModesFixture.quote).joined(separator: " ")
            + " --cli \"$(command -v wendy)\""
        try await CLIAndAgentScenario().run(
            authenticated: false,
            filePath: filePath,
            function: function,
            line: line
        ) { cli, _ in
            try await cli.sh(command) { result in
                #expect(result.status.isSuccess)
                #expect(result.stderr.isEmpty)
                #expect(result.stdout.contains(expected))

            }
        }
    }
}
