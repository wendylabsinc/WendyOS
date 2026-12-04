import Foundation
import Testing
import WendyE2ETesting

actor ApplicationRecordingFixture {
    let app: String
    let episode: TelemetryEpisodeFixture?
    private var verifiedEpisode = false

    init(capturesEpisode: Bool = false) {
        let name = "e2e-src-" + UUID().uuidString.lowercased()
        app = name
        episode = capturesEpisode ? TelemetryEpisodeFixture(name: name) : nil
    }
    private let repository = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
        .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        .deletingLastPathComponent()
    private var initialApps: [HTTPAppFixture.App]?
    #if os(Linux)
    private var recordingStore: ApplicationRecordingStore?
    #endif
    private var finishedExports = false
    private var files: String { repository.appendingPathComponent(".github/ci-tests/application-recording").path }
    private var command: String {
        "env WENDY_RUN_NO_CLOUD_FALLBACK=1 DOCKER_HOST=unix:///var/run/docker.sock "
            + "WENDY_BUILDX_BUILDER=\(app) XDG_CACHE_HOME=\"$HOME/cache-\(app)\" wendy --device 127.0.0.1:50051"
    }

    func prepare(_ cli: WendyE2ESession, agent: WendyE2ESession) async throws {
        try #require(cli.machine.os == .linux && cli.machine.isLocal && agent.machine.os == .linux && agent.machine.isLocal)
        try #require(WendyE2EEnvironment.isolation == .perTest && !WendyE2EEnvironment.parallel)
        try #require(WendyE2EEnvironment.deviceAddress == HTTPAppFixture.managedSelector)
        try #require(!httpAppTestsEnabled && !CloudReferenceFixture.enabled && !CloudReferenceFixture.lanEnabled)
        let env = ProcessInfo.processInfo.environment
        for key in ["WENDY_AGENT_SOCKET", "DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_CONFIG", "BUILDX_CONFIG"] {
            try #require((env[key] ?? "").isEmpty, "Unset \(key) for the private recording fixture")
        }
        let run = try #require(WendyE2EEnvironment.runDirectory)
        let bin = try #require(WendyE2EEnvironment.agentBinDirectory)
        let guardPath = repository.appendingPathComponent(".github/ci-tests/http-app-loop/verify_managed_agent.py").path
        try await cli.sh("python3 -I " + [guardPath, run, bin].map(LocalCLIAssertions.quote).joined(separator: " "))
        try await store(cli, phase: .before)
        let before = try await inventory(cli)
        try #require(!before.contains { $0.name == app })
        let episodes: TelemetryEpisodeFixture.Inventory = try await TelemetryEpisodeFixture().json(cli, "episodes")
        try #require(episodes.episodes.isEmpty && episodes.in_progress.isEmpty)
        try await episode?.checkCampaignBaseline(cli)
        try await resources(cli, phase: "preflight")
        // mkdir is exclusive. Only a successful preflight arms the after hook.
        try await cli.sh("mkdir \(app)")
        initialApps = before
    }

    func deploy(_ cli: WendyE2ESession) async throws {
        let q = LocalCLIAssertions.quote
        try await cli.sh("""
            set -eu
            mkdir \(app)/project
            project="$PWD/\(app)/project"
            (cd \(q(repository.path)) && CGO_ENABLED=0 go build -mod=readonly -o "$project/producer" \(q(files + "/producer/main.go")) && \
              go build -mod=readonly -o "$project/../verify" \(q(files + "/verify/main.go")))
            cd "$project"
            printf '%s\\n' 'FROM scratch' 'COPY producer /producer' 'CMD ["/producer"]' > Dockerfile
            python3 - \(q(repository.appendingPathComponent("Examples/WendyRecording/wendy.json").path)) \(app) <<'PY'
            import json, pathlib, sys
            example = json.loads(pathlib.Path(sys.argv[1]).read_text())
            grant, = example["entitlements"]
            assert grant["type"] == "episode-write"
            samples = grant["streams"]["samples"]
            pathlib.Path("wendy.json").write_text(json.dumps({"appId": sys.argv[2], "version": "1.0.0",
                "entitlements": [{"type": "episode-write", "streams": {"samples": samples}}]}))
            PY
            """)
        try await cli.sh("\(command) run --prefix \(app)/project --builder docker --skip-cloud-registration --detach --no-restart --json </dev/null")
        let owned = try await inventory(cli).filter { $0.name == app }
        try #require(owned.count == 1 && owned[0].runningState == "RUNNING")
    }

    func send(_ cli: WendyE2ESession, phase: String, acknowledgements: [String]) async throws {
        struct Receipt: Decodable { let app, id, envelope: String; let acks: [String] }
        let id = app + "-" + phase
        // Keep the exact envelopes separately from the CLI's export. A truncated
        // attach or missing remote exit frame cannot manufacture this receipt.
        let receipt = try await cli.sh(
            "timeout --kill-after=2s 25s \(command) device attach \(app) -- /producer \(phase) \(id) </dev/null > \(app)/\(phase).json && cat \(app)/\(phase).json"
        ) { result in
            try result.requireSuccess()
            return try JSONDecoder().decode(Receipt.self, from: Data(result.stdout.utf8))
        }
        try #require(receipt.app == app && receipt.id == id && receipt.acks == acknowledgements)
        try #require(!(Data(base64Encoded: receipt.envelope)?.isEmpty ?? true))
    }

    private func workspace(_ cli: WendyE2ESession) throws -> URL {
        URL(fileURLWithPath: try #require(cli.workingDirectory)).appendingPathComponent(app)
    }

    func export(_ cli: WendyE2ESession, file: String, phase: String, reclaim: Bool = false) async throws {
        try await cli.sh("\(command) data export-stream \(app) samples -o \(app)/\(file)" + (reclaim ? " --reclaim" : ""))
        try ApplicationRecordingVerifier.verifyExport(work: workspace(cli), file: file, app: app, phase: phase)
        try await cli.sh("\(app)/verify \(app)/\(file) \(app)/\(phase).json \(app) \(app)-\(phase)")
    }

    func refuseExistingOutput(_ cli: WendyE2ESession) async throws {
        let file = app + "/plain.wdr"
        let result = try await cli.sh("\(command) data export-stream \(app) samples --reclaim -o \(file)") { $0 }
        try #require(result.status.exitCode == 1 && result.readableStderr.contains("file exists"))
        try ApplicationRecordingVerifier.verifyExport(work: workspace(cli), file: "plain.wdr", app: app, phase: "first")
        try await cli.sh("\(app)/verify \(file) \(app)/first.json \(app) \(app)-first")
    }

    func expectEmpty(_ cli: WendyE2ESession, final: Bool = false) async throws {
        let file = app + "/empty-" + UUID().uuidString + ".wdr"
        try await cli.sh("\(command) data export-stream \(app) samples -o \(file)")
        try await cli.sh("test -f \(file) && test ! -s \(file)")
        if final { finishedExports = true }
    }

    func verifyEpisode(_ cli: WendyE2ESession, bufferSeconds: Int64) async throws {
        try ApplicationRecordingVerifier.verifyEpisode(work: workspace(cli), app: app, bufferSeconds: bufferSeconds)
        let buffer = "\(bufferSeconds)s"
        try await cli.sh("\(app)/verify episode \(app) \(app) \(LocalCLIAssertions.quote(buffer))")
        verifiedEpisode = true
    }

    func removeApp(_ cli: WendyE2ESession) async throws {
        try await cli.sh("\(command) device apps remove \(app) --force --cleanup")
        let remaining = try await inventory(cli)
        try #require(remaining == initialApps)
        try await store(cli, phase: .removed)
    }

    func cleanUp(_ cli: WendyE2ESession) async throws {
        guard let before = initialApps else { return }
        var failures: [String] = []
        var outputsSaved = false
        do {
            try await store(cli, phase: .save)
            outputsSaved = true
        } catch { failures.append("Preserving operator files: \(error)") }
        if let episode {
            do { try await episode.cleanUpCampaign(cli) }
            catch { failures.append("Exact campaign and episode cleanup: \(error)") }
        }
        do {
            if try await inventory(cli).contains(where: { $0.name == app }) { try await removeApp(cli) }
            let remaining = try await inventory(cli)
            try #require(remaining == before)
            if outputsSaved {
                try await store(cli, phase: .retire)
            }
        } catch { failures.append("App, socket or journal cleanup: \(error)") }
        do { try await resources(cli, phase: "cleanup") }
        catch { failures.append("Builder/image cleanup: \(error)") }
        do {
            let work = try #require(cli.workingDirectory)
            if outputsSaved { try FileManager.default.removeItem(at: URL(fileURLWithPath: work).appendingPathComponent(app)) }
        } catch { failures.append("Workspace cleanup: \(error)") }
        try #require(failures.isEmpty, "\(failures.joined(separator: "\n"))")
    }

    private enum StorePhase { case before, removed, save, retire }

    private func store(_ cli: WendyE2ESession, phase: StorePhase) async throws {
        #if os(Linux)
        if phase == .before { recordingStore = try await ApplicationRecordingStore(cli: cli, app: app) }
        let store = try #require(recordingStore)
        try store.requireOwner()
        if phase == .save {
            try store.archive.save(from: store.work, episode: episode != nil, complete: verifiedEpisode || finishedExports)
            return
        }
        try store.requireAbsentSockets()
        switch phase {
        case .before:
            try #require(try ApplicationRecordingArchive.type(of: store.journal) == nil, "Journal already exists")
        case .retire:
            try store.archive.retire(store.journal, expecting: verifiedEpisode ? .retained : (finishedExports ? .drained : .preserve))
        case .removed, .save: break
        }
        #else
        throw CocoaError(.featureUnsupported)
        #endif
    }

    private func inventory(_ cli: WendyE2ESession) async throws -> [HTTPAppFixture.App] {
        try await cli.sh("\(command) --json device apps list") { result in
            try result.requireSuccess()
            return try JSONDecoder().decode([HTTPAppFixture.App].self, from: Data(result.stdout.utf8))
                .sorted { $0.name < $1.name }
        }
    }

    private func resources(_ cli: WendyE2ESession, phase: String) async throws {
        let script = repository.appendingPathComponent("swift/Scripts/E2ESourceBuildResources.py").path
        try await cli.sh("python3 -I \(LocalCLIAssertions.quote(script)) \(app) \(phase)")
    }
}
