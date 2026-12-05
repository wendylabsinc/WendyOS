import Foundation
import Testing
import WendyE2ETesting

/// Explicit opt-in: builds and mutates only a uniquely named app on the selected device.
let httpAppTestsEnabled = ProcessInfo.processInfo.environment["WENDY_E2E_HTTP_APP"] == "true"

let managedHTTPAppTestsEnabled =
    ProcessInfo.processInfo.environment["WENDY_E2E_MANAGED_HTTP_APP"] == "true"
let directHTTPAppTestsEnabled = httpAppTestsEnabled || managedHTTPAppTestsEnabled

struct HTTPAppFixture: Sendable {
    static let managedContainerd = ["ctr", "--address", "/run/containerd/containerd.sock", "-n", "default"]
    static let managedSelector = "127.0.0.1:50051"
    let app = "e2e-" + UUID().uuidString.lowercased()
    let port: Int
    let device: String
    let httpHost: String
    let volume: VolumeCleanup?
    let mountPath: String
    let mode: ProjectMode
    let allowKeylessInventoryWarning: Bool

    enum ProjectMode: Sendable { case sourceBuild, prebuiltCompose, telemetryCompose }

    struct InvalidLANDevice: Error, CustomStringConvertible {
        var description: String {
            "HTTP app fixture requires a plain dotted LAN hostname or IPv4 address; transport selectors, ports and credentials are unsupported"
        }
    }

    struct InvalidManagedTarget: Error {}

    init(
        device: String,
        mode: ProjectMode,
        persistedData: Bool = false,
        sharedVolume: VolumeCleanup? = nil,
        managedPort: Int? = nil,
        allowKeylessInventoryWarning: Bool = false
    ) throws {
        if let managedPort {
            guard device == Self.managedSelector else { throw InvalidManagedTarget() }
            port = managedPort
            self.device = device
            httpHost = "127.0.0.1"
        } else {
            port = Int.random(in: 30_000...49_999)
            self.device = try Self.requireLANDevice(device)
            httpHost = device
        }
        self.mode = mode
        volume = sharedVolume ?? (persistedData ? VolumeCleanup(name: app + "-data") : nil)
        mountPath = sharedVolume == nil ? "/data" : "/mnt/shared"
        self.allowKeylessInventoryWarning = allowKeylessInventoryWarning
    }

    static func requireLANDevice(_ device: String?) throws -> String {
        guard let device, device.utf8.count <= 253 else { throw InvalidLANDevice() }
        let alphanumeric: (UInt8) -> Bool = {
            (48...57).contains($0) || (65...90).contains($0) || (97...122).contains($0)
        }
        let labels = device.split(separator: ".", omittingEmptySubsequences: false)
        guard labels.count >= 2,
            labels.allSatisfy({ label in
                !label.isEmpty && label.utf8.count <= 63
                    && alphanumeric(label.utf8.first!) && alphanumeric(label.utf8.last!)
                    && label.utf8.allSatisfy { alphanumeric($0) || $0 == 45 }
            })
        else { throw InvalidLANDevice() }
        if device.utf8.allSatisfy({ (48...57).contains($0) || $0 == 46 }) {
            guard labels.count == 4,
                labels.allSatisfy({ Int($0).map { (0...255).contains($0) } ?? false })
            else { throw InvalidLANDevice() }
        }
        return device
    }
    // Official Python multiarch index; linux/arm64 layers total about 20 MB compressed.
    static let prebuiltImage =
        "docker.io/library/python@sha256:303398d5c9f110790bce60d64f902e51e1a061e33292985c72bf6cd07960bf09"

    var command: String { command(json: true) }

    func command(json: Bool) -> String {
        return
            "env WENDY_RUN_NO_CLOUD_FALLBACK=1 wendy \(json ? "--json" : "--json=false") --device \(Self.quote(device))"
    }
    var buildHostArgument: String { "--build-host=\(Self.quote(device))" }
    var url: String { "http://\(httpHost):\(port)/ready" }

    struct App: Decodable, Equatable, Sendable {
        let name: String
        let version: String?
        let runningState: String?
        let httpPort: Int?
    }

    struct ImageCleanupUnverified: Error, CustomStringConvertible {
        let app: String
        var description: String {
            "Unresolved owned image: app \(app), repository \(app):latest. Deployment may have imported an image without creating a container; app inventory cannot verify or remove that image. Exact image inspection/cleanup is required; no shared cache prune was attempted."
        }
    }

    struct Response: Decodable, Sendable {
        let app: String
        let instance: String
        let version: String
        let requests: Int
        let burstBytesPerStream: Int
    }

    struct ReadinessFailure: Decodable, Sendable {
        let status: String
        let readiness: String
    }

    struct RunResult: Decodable, Sendable {
        let device: String
        let app: String
        let status: String
        let readiness: String
        let url: String?
        let endpoints: [Endpoint]?

        struct Endpoint: Decodable, Equatable {
            let app: String
            let url: String
        }
    }

    static func scenario(device: String? = WendyE2EEnvironment.deviceAddress) throws -> CLIAndAgentScenario {
        // Reject explicit transport selectors before setup can issue any command.
        _ = try requireLANDevice(device)
        try #require(
            (ProcessInfo.processInfo.environment["WENDY_AGENT_SOCKET"] ?? "").isEmpty,
            "Unset WENDY_AGENT_SOCKET before a device test; it overrides --device"
        )
        try #require(
            WendyE2EEnvironment.isolation != .none,
            "HTTP app tests require an isolated HOME"
        )
        return CLIAndAgentScenario(
            before: { cli, _ in
                try #require(
                    cli.machine.isLocal && cli.machine.os != .windows,
                    "LAN fixture preparation requires a local POSIX CLI host"
                )
                #if os(macOS) || os(Linux)
                    let env = ProcessInfo.processInfo.environment
                    let home = try #require(cli.env["HOME"])
                    try await LANHeldCertificate.prepare(cli, home: URL(fileURLWithPath: home),
                        override: cli.env["WENDY_CONFIG_DIR"] ?? env["WENDY_CONFIG_DIR"],
                        socket: env["WENDY_AGENT_SOCKET"], timeout: env["WENDY_E2E_TEST_TIMEOUT_SECONDS"])
                #endif
            },
            after: { cli, _ in
                try await cli.sh(#"rm -f "$HOME/.wendy/config.json""#)
            }
        )
    }

    static func runDirect(
        managedAfter: CLIAndAgentScenario.Hook? = nil,
        filePath: String = #filePath,
        function: String = #function,
        line: Int = #line,
        _ body: @escaping CLIAndAgentScenario.Hook
    ) async throws {
        guard managedHTTPAppTestsEnabled else {
            try await scenario().run(filePath: filePath, function: function, line: line, body)
            return
        }
        let local = try CLIAndAgentScenario(before: managedAgentVerification(), after: managedAfter)
        try await local.run(
            authenticated: false,
            filePath: filePath,
            function: function,
            line: line,
            body
        )
    }

    static func managedAgentVerification() throws -> CLIAndAgentScenario.Hook {
        try #require(
            !httpAppTestsEnabled && !CloudReferenceFixture.enabled
                && !CloudReferenceFixture.lanEnabled
        )
        try #require(WendyE2EEnvironment.deviceAddress == managedSelector)
        try #require(WendyE2EEnvironment.isolation == .perTest)
        try #require(WendyE2EMachine.cli.isLocal && WendyE2EMachine.agent.isLocal)
        try #require((ProcessInfo.processInfo.environment["WENDY_AGENT_SOCKET"] ?? "").isEmpty)
        let run = try #require(WendyE2EEnvironment.runDirectory)
        let bin = try #require(WendyE2EEnvironment.agentBinDirectory)
        return { cli, _ in
            try await verifyManagedAgent(cli, ["verify", run, bin])
        }
    }

    static func verifyManagedAgent(_ cli: WendyE2ESession, _ arguments: [String]) async throws {
        #if os(Linux)
            try #require(cli.machine.isLocal && cli.machine.os == .linux)
            let tool = URL(fileURLWithPath: try WendyE2ESession.processRunnerPath())
                .deletingLastPathComponent().appendingPathComponent("swift-e2e-testing")
            let result = try await cli.run(
                executable: tool.path, arguments: ["managed-agent"] + arguments, timeoutSeconds: 5)
            try result.requireSuccess()
        #else
            throw AppTerminalError("Managed Agent verification requires the local Linux CLI")
        #endif
    }

    static func withApp(
        cli: WendyE2ESession,
        waitReady: Bool = false,
        body: @Sendable (HTTPAppFixture) async throws -> Void
    ) async throws {
        try await withProject(cli: cli) { fixture in
            try await fixture.deploy(cli, waitReady: waitReady)
            try await body(fixture)
        }
    }

    static func withComposeApp(
        cli: WendyE2ESession,
        telemetry: Bool = false,
        allowKeylessInventoryWarning: Bool = false,
        body: @Sendable (HTTPAppFixture) async throws -> Void
    ) async throws {
        // The immutable public image is shared cache content, not an app-owned
        // image tag. Remove the exact owned app; never delete that shared image.
        try await withProject(
            cli: cli,
            imageMayBeImported: false,
            mode: telemetry ? .telemetryCompose : .prebuiltCompose,
            allowKeylessInventoryWarning: allowKeylessInventoryWarning
        ) {
            fixture in
            try await fixture.deploy(cli, waitReady: false)
            try await body(fixture)
        }
    }

    static func allocateManagedPort(
        _ cli: WendyE2ESession,
        excluding: Int? = nil
    ) async throws -> Int {
        try #require(
            managedHTTPAppTestsEnabled && WendyE2EEnvironment.deviceAddress == managedSelector
        )
        #if os(Linux)
            try #require(cli.machine.isLocal && cli.machine.os == .linux)
            let tool = URL(fileURLWithPath: try WendyE2ESession.processRunnerPath())
                .deletingLastPathComponent().appendingPathComponent("swift-e2e-testing")
            let result = try await cli.run(
                executable: tool.path, arguments: ["managed-port"] + (excluding.map { [String($0)] } ?? []),
                timeoutSeconds: 10, requireUTF8: true)
            try result.requireSuccess()
            let port = try #require(UInt16(result.stdout.trimmingCharacters(in: .whitespacesAndNewlines)))
            try #require(port >= 1024 && Int(port) != excluding)
            return Int(port)
        #else
            throw AppTerminalError("Managed HTTP port selection requires the local Linux CLI")
        #endif
    }

    static func withProject<Output: Sendable>(
        cli: WendyE2ESession,
        deviceAddress: String? = WendyE2EEnvironment.deviceAddress,
        imageMayBeImported: Bool = true,
        mode: ProjectMode = .sourceBuild,
        persistedData: Bool = false,
        sharingWith owner: HTTPAppFixture? = nil,
        deferredCleanup: DeferredVolumeCleanup? = nil,
        allowKeylessInventoryWarning: Bool = false,
        body: @Sendable (HTTPAppFixture) async throws -> Output
    ) async throws -> Output {
        let device = try #require(deviceAddress)
        try #require(
            cli.machine.isLocal && cli.machine.os != .windows,
            "Fixture requires a local POSIX CLI host"
        )
        let sharedVolume: VolumeCleanup?
        if let owner {
            sharedVolume = try #require(owner.volume)
            try #require(owner.device == device && !persistedData && mode == .prebuiltCompose)
        } else {
            sharedVolume = nil
        }
        let managedPort = managedHTTPAppTestsEnabled ? try await allocateManagedPort(cli) : nil
        let fixture = try HTTPAppFixture(
            device: device,
            mode: mode,
            persistedData: persistedData,
            sharedVolume: sharedVolume,
            managedPort: managedPort,
            allowKeylessInventoryWarning: allowKeylessInventoryWarning
        )
        let before = try await fixture.inventory(cli)
        try #require(!before.contains { $0.name == fixture.app })
        var initialVolumes: [Volume]?
        if let owner {
            try #require(
                before.contains {
                    $0.name == owner.app && $0.httpPort == owner.port
                        && $0.runningState == "RUNNING"
                }
            )
            try await owner.requireVolumeOwners(cli, owners: [owner.app])
            try #require(!before.contains { $0.httpPort == fixture.port })
        } else if let name = fixture.volume?.name {
            let volumes = try await fixture.volumes(cli)
            try #require(
                !volumes.contains { $0.name == name },
                "Volume already exists: \(name)"
            )
            try #require(!before.contains { $0.httpPort == fixture.port })
            initialVolumes = volumes
        }
        // A pre-existing listener must never be mistaken for this service's readiness.
        try await fixture.checkTCP(cli, .unused)

        let cleanVolume: (@Sendable (WendyE2ESession) async throws -> Void)?
        if let volume = fixture.volume, let initialVolumes {
            cleanVolume = { cli in
                do {
                    try await fixture.cleanVolume(
                        cli,
                        volume: volume,
                        initialApps: before,
                        initialVolumes: initialVolumes
                    )
                } catch {
                    Issue.record(
                        "Verify residual volume \(volume.name) for \(fixture.app) on \(device): \(error)"
                    )
                    throw error
                }
            }
        } else {
            cleanVolume = nil
        }
        if let deferredCleanup {
            try await deferredCleanup.register(try #require(cleanVolume))
        }
        let result: Result<Output, any Error>
        var cleanupError: (any Error)?
        do {
            try await fixture.prepare(cli)
            result = .success(try await body(fixture))
        } catch {
            result = .failure(error)
        }
        do {
            let remaining = try await fixture.inventory(cli)
            if remaining.contains(where: { $0.name == fixture.app }) {
                let imageCleanup = mode == .sourceBuild ? "--cleanup" : ""
                try await cli.sh(
                    "\(fixture.command) device apps remove \(quote(fixture.app)) --force \(imageCleanup)"
                )
            } else if imageMayBeImported {
                // Container inventory cannot prove that an earlier image import was undone.
                // The public CLI has no exact image-only cleanup command. Never prune
                // shared caches or pretend that an absent container proves no image leaked.
                throw ImageCleanupUnverified(app: fixture.app)
            }
            let cleaned = try await fixture.inventory(cli)
            try #require(!cleaned.contains { $0.name == fixture.app }, "Owned app must be removed")
            // Preserve the exact unrelated inventory identities through the whole journey.
            #expect(cleaned.sorted { $0.name < $1.name } == before.sorted { $0.name < $1.name })
        } catch {
            Issue.record("HTTP fixture cleanup failed for \(fixture.app): \(error)")
            cleanupError = cleanupError ?? error
        }
        if deferredCleanup == nil {
            do {
                try await cleanVolume?(cli)
            } catch {
                cleanupError = cleanupError ?? error
            }
        }
        let output = try result.get()
        if let cleanupError { throw cleanupError }
        return output
    }

    func inventory(_ cli: WendyE2ESession) async throws -> [App] {
        let result = try await cli.sh("\(command) device apps list") { result in
            try result.requireSuccess()
            #expect(inventoryDiagnosticIsAllowed(result.stderr))
            return result
        }
        return try JSONDecoder().decode([App].self, from: Data(result.stdout.utf8))
    }

    func inventoryDiagnosticIsAllowed(_ stderr: String) -> Bool {
        if stderr.isEmpty { return true }
        guard allowKeylessInventoryWarning else { return false }
        let notice =
            "\(device) is not enrolled: its identity was not verified against a saved device binding, and this connection is not encrypted.\n"
        return stderr == notice
    }

    @discardableResult
    func requireState(
        _ cli: WendyE2ESession,
        _ state: String,
        expectedVersion: String? = "1.0.0"
    ) async throws -> App {
        try requireState(try await inventory(cli), state, expectedVersion: expectedVersion)
    }

    @discardableResult
    func requireState(_ inventory: [App], _ state: String, expectedVersion: String?) throws -> App {
        let apps = inventory.filter { $0.name == app }
        try #require(apps.count == 1, "Exactly one owned app must be listed")
        #expect(apps[0].runningState == state)
        if let expectedVersion { #expect(apps[0].version == expectedVersion) }
        #expect(apps[0].httpPort == port)
        return apps[0]
    }

    func response(
        _ cli: WendyE2ESession,
        endpoint: String? = nil,
        resolve: String? = nil,
        retryStartup: Bool = true,
        expectedVersion: String = "1.0.0",
        timeoutSeconds: Int = 2
    ) async throws -> Response {
        // Detached start acknowledges no readiness, so only that path may poll startup.
        let retry =
            retryStartup
            ? "--retry 20 --retry-delay 1 --retry-connrefused --retry-max-time 20" : "--retry 0"
        let mapping = resolve.map { "--resolve " + Self.quote($0) } ?? ""
        let result = try await cli.sh(
            "curl --noproxy '*' \(mapping) --fail --silent --show-error \(retry) --max-time \(timeoutSeconds) \(Self.quote(endpoint ?? url))"
        ) { result in
            try result.requireSuccess()
            return result
        }
        let response = try JSONDecoder().decode(Response.self, from: Data(result.stdout.utf8))
        #expect(response.app == app)
        #expect(response.version == expectedVersion)
        #expect(!response.instance.isEmpty)
        #expect(response.requests > 0)
        return response
    }

    func setVersion(_ cli: WendyE2ESession, _ version: String) async throws {
        if FirstAppWorkspace.local(cli) {
            try AppsFixtureFiles.withRoot(cli) { root in
                let path = app + "/wendy.json"
                let document = try JSONSerialization.jsonObject(with: root.read(path))
                guard var config = document as? [String: Any], var env = config["env"] as? [String: Any]
                else {
                    throw AppTerminalError("Expected HTTP app manifest with an environment object")
                }
                config["version"] = version
                env["E2E_HTTP_VERSION"] = version
                config["env"] = env
                let bytes = try JSONSerialization.data(
                    withJSONObject: config, options: [.sortedKeys, .withoutEscapingSlashes])
                try root.overwrite(bytes, to: path)
            }
            return
        }
        // Keep the manifest on its CLI machine when this session uses another host.
        let script = """
            import json
            from pathlib import Path
            p = Path(\(String(reflecting: app))) / 'wendy.json'
            config = json.loads(p.read_text())
            config['version'] = \(String(reflecting: version))
            config['env']['E2E_HTTP_VERSION'] = \(String(reflecting: version))
            p.write_text(json.dumps(config))
            """
        try await cli.sh("python3 -c \(Self.quote(script))")
    }

    struct LogEntry: Decodable, Sendable {
        let timestamp: String
        let severity: String
        let service: String?
        let body: String
        let attributes: [String: String]?
    }

    func logs(
        _ cli: WendyE2ESession,
        tail: Int = 20,
        level: String = "info"
    ) async throws -> [LogEntry] {
        let result = try await cli.sh(
            "\(command) device logs --app \(Self.quote(app)) --tail \(tail) --level \(level) --no-follow"
        ) { result in
            try result.requireSuccess()
            return result
        }
        return try Self.decodeLogs(result.stdout)
    }

    static func decodeLogs(_ stdout: String) throws -> [LogEntry] {
        try stdout.split(separator: "\n").map {
            try JSONDecoder().decode(LogEntry.self, from: Data($0.utf8))
        }
    }

    func marker(_ stream: String, _ response: Response) -> String {
        "e2e \(stream) app=\(app) instance=\(response.instance) version=\(response.version) request=\(response.requests)"
    }

    func requireReplay(
        _ cli: WendyE2ESession,
        containing response: Response
    ) async throws -> [LogEntry] {
        // Observe telemetry ingestion without generating more application
        // output. Retry only missing markers, never command/JSON failures.
        var entries: [LogEntry] = []
        for attempt in 0..<5 {
            entries = try await logs(cli)
            if entries.contains(where: { $0.body.contains(marker("stdout", response)) })
                && entries.contains(where: { $0.body.contains(marker("stderr", response)) })
            {
                return entries
            }
            if attempt < 4 { try await cli.sh("sleep 1") }
        }
        try #require(
            false,
            "Both request markers must reach stored replay within five bounded reads"
        )
        return entries
    }

    func stop(_ cli: WendyE2ESession, expectedVersion: String? = "1.0.0") async throws {
        try await cli.sh("\(command) device apps stop \(Self.quote(app))") { result in
            try #require(result.status.isSuccess)
            let object =
                try JSONSerialization.jsonObject(with: Data(result.stdout.utf8))
                as? [String: String]
            #expect(object?["app"] == app)
            #expect(object?["status"] == "stopped")
            #expect(object?["action"] == "stop")
        }
        try await requireState(cli, "STOPPED", expectedVersion: expectedVersion)
        try await cli.sh("curl --silent --max-time 2 \(Self.quote(url))") { result in
            #expect(result.status.isFailure, "Stopped service must not answer HTTP")
        }
    }

    func start(_ cli: WendyE2ESession) async throws {
        try await cli.sh("\(command) device apps start \(Self.quote(app)) --detach") { result in
            try #require(result.status.isSuccess)
            let object =
                try JSONSerialization.jsonObject(with: Data(result.stdout.utf8))
                as? [String: String]
            #expect(object?["app"] == app)
            #expect(object?["status"] == "started")
            #expect(object?["action"] == "start")
            #expect(object?["restartPolicy"] == "unless-stopped")
        }
    }

    func prepare(_ cli: WendyE2ESession) async throws {
        let source = Self.supportDirectory.path
        var entitlements: [[String: Any]] = [
            ["type": "network", "mode": "host"], ["type": "http", "port": port],
        ]
        if let volumeName = volume?.name {
            entitlements.append(["type": "persist", "name": volumeName, "path": mountPath])
        }
        let config: [String: Any] = [
            "appId": app, "version": "1.0.0", "language": "python",
            "env": ["E2E_HTTP_PORT": String(port)],
            "entitlements": entitlements,
            "readiness": ["tcpSocket": ["port": port], "timeoutSeconds": 20],
        ]
        let data = try JSONSerialization.data(withJSONObject: config, options: [.sortedKeys])
        let configText = String(decoding: data, as: UTF8.self)
        try await cli.sh(
            """
            set -eu
            mkdir -p \(Self.quote(app))
            cp \(Self.quote(source))/Dockerfile \(Self.quote(source))/main.py \(Self.quote(app))/
            printf '%s' \(Self.quote(configText)) > \(Self.quote(app))/wendy.json
            """
        )
        if mode != .sourceBuild {
            let file = mode == .telemetryCompose ? "telemetry_app.py" : "main.py"
            let payload = try String(contentsOfFile: source + "/" + file, encoding: .utf8)
            let compose: [String: Any] = [
                "services": [
                    "web": [
                        "image": mode == .telemetryCompose
                            ? "localhost/e2e-telemetry-sdk:1.45.2" : Self.prebuiltImage,
                        "network_mode": "host",
                        "command": ["python3", "-u", "-c", payload],
                        "restart": "no",
                    ]
                ]
            ]
            let composeData = try JSONSerialization.data(
                withJSONObject: compose,
                options: [.sortedKeys, .withoutEscapingSlashes]
            )
            try await cli.sh(
                "printf '%s' \(Self.quote(String(decoding: composeData, as: UTF8.self))) > \(Self.quote(app))/compose.yml"
            )
        }

    }

    func deploy(
        _ cli: WendyE2ESession,
        waitReady: Bool = false,
        expectedVersion: String = "1.0.0",
        environment: [String: String] = [:]
    ) async throws {
        let flags = waitReady ? "--wait-ready --readiness-timeout 20s" : ""
        let overrides = environment.sorted { $0.key < $1.key }.map { key, value in
            "--env " + Self.quote("\(key)=\(value)")
        }.joined(separator: " ")
        let builder = mode == .sourceBuild ? buildHostArgument : ""
        try await cli.sh(
            "\(command) run --prefix \(Self.quote(app)) \(builder) --skip-cloud-registration --detach --no-restart \(flags) \(overrides)"
        ) { result in
            try #require(result.status.isSuccess)
            let output = try JSONDecoder().decode(RunResult.self, from: Data(result.stdout.utf8))
            try #require(output.app == app)
            #expect(output.status == (waitReady ? "ready" : "started"))
            #expect(output.readiness == (waitReady ? "passed" : "not_checked"))
            if waitReady {
                // Check the declared TCP readiness condition immediately. Retrying here
                // would conceal a CLI that reports ready before the port accepts connections.
                try await checkTCP(cli, .ready)
            }
            let endpoint = try #require(output.url)
            if mode != .sourceBuild && !waitReady {
                try #require(output.endpoints == [.init(app: app, url: endpoint)])
            }
            let components = try #require(URLComponents(string: endpoint))
            let host = try #require(components.host)
            try #require(components.port == port && endpoint == "http://\(host):\(port)")
            let address = try await verifiedAddress(
                cli,
                reportedDevice: output.device,
                urlHost: host
            )
            let reported = try await response(
                cli,
                endpoint: endpoint + "/ready",
                resolve: "\(host):\(port):\(address)",
                retryStartup: !waitReady,
                expectedVersion: expectedVersion
            )
            if mode != .sourceBuild {
                let direct = try await response(
                    cli,
                    retryStartup: false,
                    expectedVersion: expectedVersion
                )
                try #require(direct.instance == reported.instance)
            }
        }
    }

    func verifiedAddress(
        _ cli: WendyE2ESession,
        reportedDevice: String,
        urlHost: String
    ) async throws -> String {
        if device == Self.managedSelector {
            try #require(reportedDevice == device || reportedDevice == httpHost)
            // Host networking can advertise the guest's interface rather than loopback.
            let result = try await cli.sh("ip -j -4 address show") { result in
                try result.requireSuccess()
                return result
            }
            struct Interface: Decodable {
                struct Address: Decodable { let local: String }
                let addr_info: [Address]
            }
            let interfaces = try JSONDecoder().decode(
                [Interface].self,
                from: Data(result.stdout.utf8)
            )
            try #require(interfaces.flatMap(\.addr_info).contains { $0.local == urlHost })
            return urlHost
        }
        // Agent connections report a host or host:port. The entitlement URL may
        // spell the same board as its IPv4 address or its DNS name.
        let authority = reportedDevice.split(separator: ":", omittingEmptySubsequences: false)
        try #require(authority.count == 1 || authority.count == 2)
        if authority.count == 2 {
            let agentPort = try #require(UInt16(authority[1]))
            try #require(agentPort > 0)
        }
        func hostname(_ value: String) throws -> String {
            try Self.requireLANDevice(value.hasSuffix(".") ? String(value.dropLast()) : value)
        }
        let agentHost = try hostname(String(authority[0]))
        let httpHost = try hostname(urlHost)
        #if os(macOS) || os(Linux)
            if cli.machine.isLocal && cli.machine.os == .current {
                let tool = URL(fileURLWithPath: try WendyE2ESession.processRunnerPath())
                    .deletingLastPathComponent().appendingPathComponent("swift-e2e-testing")
                let result = try await cli.run(
                    executable: tool.path,
                    arguments: ["_http-app-address", device, agentHost, httpHost],
                    timeoutSeconds: 30,
                    requireUTF8: true
                )
                try result.requireSuccess()
                return result.stdout.trimmingCharacters(in: .whitespacesAndNewlines)
            }
        #endif
        // Split-host sessions must query the CLI machine's resolver.
        let script = """
            import socket, sys
            def addresses(host):
                return {row[4][0] for row in socket.getaddrinfo(host, None, socket.AF_INET, socket.SOCK_STREAM)}
            target, agent, http = map(addresses, sys.argv[1:])
            if not (agent <= target and http <= target and agent & http):
                sys.exit('detached device or HTTP host differs from selected LAN target')
            print(sorted(agent & http)[0])
            """
        let args = [script, device, agentHost, httpHost].map(Self.quote).joined(separator: " ")
        let fallback = "python3 -I -c " + args
        var command = fallback
        if !cli.machine.isLocal, cli.machine.os == .linux || cli.machine.os == .macOS,
            let bin = WendyE2EEnvironment.cliBinDirectory, !bin.isEmpty
        {
            let tool = Self.quote(bin + "/swift-e2e-testing")
            let runner = Self.quote(bin + "/wendy-e2e-process")
            let hosts = [device, agentHost, httpHost].map(Self.quote).joined(separator: " ")
            command = """
                if [ -x \(tool) ] && [ -x \(runner) ]; then
                    exec \(tool) _http-app-address \(hosts)
                fi
                exec \(fallback)
                """
        }
        return try await cli.sh(command) { result in
            try result.requireSuccess()
            return result.stdout.trimmingCharacters(in: .whitespacesAndNewlines)
        }
    }

    static let supportDirectory = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
        .deletingLastPathComponent().deletingLastPathComponent()
        .deletingLastPathComponent().deletingLastPathComponent()
        .appendingPathComponent(".github/ci-tests/http-app-loop")

    static func quote(_ value: String) -> String {
        "'" + value.replacingOccurrences(of: "'", with: "'\\''") + "'"
    }
}
