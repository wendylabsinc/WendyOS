import Foundation
import Testing
import WendyE2ETesting

actor BridgeAppFixture {
    enum Mode: String { case egress, avahi }

    static let selectedMode = ProcessInfo.processInfo.environment["WENDY_E2E_BRIDGE_CASE"].flatMap(
        Mode.init(rawValue:)
    )
    private let app = "bridge-" + UUID().uuidString.lowercased()
    private let mode: Mode
    private var ownsApp = false
    private var endpointDigest: String?
    private static let service = HTTPAppFixture.supportDirectory.appendingPathComponent(
        "bridge_http.py"
    )
    private static let observer = HTTPAppFixture.supportDirectory.appendingPathComponent(
        "bridge_runtime.py"
    )
    private static let command = NetworkAppFixture.command

    init(_ mode: Mode) { self.mode = mode }

    struct Network: Decodable {
        let ip, fileSHA256: String
    }

    private func observe(_ cli: WendyE2ESession, _ args: [String]) async throws -> Data {
        let command = ([Self.observer.path] + args).map(LocalCLIAssertions.quote).joined(
            separator: " "
        )
        return try await cli.sh("python3 -BI " + command) { result in
            try result.requireSuccess()
            return Data(result.stdout.utf8)
        }
    }

    func prepare(_ cli: WendyE2ESession, _ agent: WendyE2ESession) async throws {
        try #require(
            cli.machine.isLocal && agent.machine.isLocal && cli.machine.os == .linux
                && agent.machine.os == .linux
        )
        try #require(WendyE2EEnvironment.deviceAddress == "127.0.0.1:50051")
        try #require(WendyE2EEnvironment.isolation == .perTest && !WendyE2EEnvironment.parallel)
        let env = ProcessInfo.processInfo.environment
        try #require((env["WENDY_AGENT_SOCKET"] ?? "").isEmpty)
        let run = try #require(WendyE2EEnvironment.runDirectory)
        let bin = try #require(WendyE2EEnvironment.agentBinDirectory)
        let image: String
        if mode == .avahi {
            image = try #require(env["WENDY_E2E_AVAHI_IMAGE"])
            try #require(
                image.wholeMatch(of: #/[a-z0-9][a-z0-9./:_-]*@sha256:[0-9a-f]{64}/#) != nil
            )
        } else {
            image = HTTPAppFixture.prebuiltImage
        }
        endpointDigest = try await BridgeAppRuntime.verifyBefore(
            cli,
            run: run,
            binaries: bin,
            image: image,
            mode: mode
        )
        try #require(try await NetworkAppFixture.inventory(cli).isEmpty)
        try await cli.sh("mkdir \(app)")
        ownsApp = true
        try await writeProject(cli, image: image)
    }

    private func writeProject(_ cli: WendyE2ESession, image: String) async throws {
        let service = try String(contentsOf: Self.service, encoding: .utf8)
        let documents = try BridgeAppProject.documents(
            app: app,
            image: image,
            mode: mode,
            service: service
        )
        try await LocalCLIAssertions.write(
            cli,
            path: app + "/wendy.json",
            text: documents.project
        )
        try await LocalCLIAssertions.write(
            cli,
            path: app + "/compose.yml",
            text: documents.compose
        )
    }

    func deploy(_ cli: WendyE2ESession) async throws -> Network {
        try await cli.sh(
            "\(Self.command) run --prefix \(app) --skip-cloud-registration --detach --no-restart </dev/null"
        )
        try #require(try await NetworkAppFixture.inventory(cli) == [app])
        let facts = try await BridgeAppState.collectFacts(
            cli,
            app: app,
            mode: mode == .egress ? .egress : .avahi
        )
        let state = try BridgeAppState.evaluate(
            facts,
            app: app,
            mode: mode == .egress ? .egress : .avahi
        )
        try await LocalCLIAssertions.write(cli, path: app + "/network.json", text: state.receipt)
        return state.network
    }

    private func attach(_ cli: WendyE2ESession, _ args: [String]) async throws {
        let arguments = args.map(LocalCLIAssertions.quote).joined(separator: " ")
        try await cli.sh(
            "timeout -k 3s 55s \(Self.command) device attach \(app)_web -- python3 -I /tmp/bridge_http.py \(arguments) </dev/null"
        )
    }

    func checkEndpoint(_ cli: WendyE2ESession) async throws {
        let digest = try #require(endpointDigest)
        let service = LocalCLIAssertions.quote(Self.service.path)
        try await cli.sh(
            "python3 -BI \(service) fetch 192.0.2.2 8080 \(UUID().uuidString.lowercased()) \(digest) 192.0.2.1"
        )
    }

    func transfer(_ cli: WendyE2ESession, network: Network) async throws {
        let nonce = UUID().uuidString.lowercased()
        switch mode {
        case .egress:
            let digest = try #require(endpointDigest)
            try await attach(
                cli,
                [
                    "fetch", "127.0.0.1", "8080", UUID().uuidString.lowercased(),
                    network.fileSHA256, "127.0.0.1",
                ]
            )
            try await attach(cli, ["fetch", "192.0.2.2", "8080", nonce, digest, network.ip])
            try await BridgeAppRuntime.verifyReceipt(cli, app: app, nonce: nonce, location: "peer")
        case .avahi:
            try await attach(cli, ["avahi", network.ip, nonce, network.fileSHA256])
            try await BridgeAppRuntime.verifyReceipt(cli, app: app, nonce: nonce, location: "app")
        }
    }

    func cleanup(_ cli: WendyE2ESession) async throws {
        guard ownsApp else { return }
        if try await NetworkAppFixture.inventory(cli).contains(app) {
            try await cli.sh("\(Self.command) device apps remove \(app) --force")
        }
        _ = try await observe(cli, ["removed", app])
        try #require(try await NetworkAppFixture.inventory(cli).isEmpty)
        ownsApp = false
    }
}
