import Foundation
import Testing
import WendyE2ETesting

@Suite
struct `'wendy data record'` {
    /**
     Starting a detached telemetry episode returns its ID. Status identifies
     that recording and its sole source. Stopping it seals the same episode,
     removes it from active status, and exposes it in the finalized inventory.
     */
    @Test(
        .enabled(
            if: TelemetryEpisodeFixture.available,
            "Requires a private managed Linux Agent on loopback"
        )
    )
    func `records a telemetry episode and lists it after sealing`() async throws {
        let fixture = TelemetryEpisodeFixture()
        try await fixture.run { cli, started in
            try await fixture.stop(cli, started)
            let status: TelemetryEpisodeFixture.Status = try await fixture.json(cli, "status")
            try #require(status.reports_in_progress && (status.in_progress ?? []).isEmpty)
            let list: TelemetryEpisodeFixture.Inventory = try await fixture.json(cli, "episodes")
            try #require(list.in_progress.isEmpty && list.episodes.count == 1)
            let episode = try #require(list.episodes.first)
            #expect(
                episode.id == started.id && episode.name == started.name
                    && episode.state == "complete"
            )
        }
    }

    /**
     The operator records two episodes from the same camera. After the first
     recording stops, the camera is released and its input pattern changes.
     Both downloads must decode to their own observed patterns and retain
     the source identity, sample byte ranges, checksums and capture times.
     */
    @Test(
        .enabled(
            if: WendyE2EMachine.current.os == .linux
                && ProcessInfo.processInfo.environment["WENDY_E2E_CAMERA_EPISODES"] == "1",
            "Requires the reserved virtual camera and private managed Linux Agent"
        )
    )
    func `records and reopens a camera with distinct verified episode frames`() async throws {
        #if os(Linux)
            let fixture = try MediaEpisodeFixture()
            let scenario = CLIAndAgentScenario(
                before: { try await fixture.before($0, agent: $1) },
                after: { cli, _ in try await fixture.after(cli) }
            )
            try await scenario.run(authenticated: false) { cli, _ in
                let owner = try await fixture.owner(cli)
                let label = try owner["label"].text
                try await fixture.idle()
                var captures: [(id: String, directory: URL, manifest: MediaJSON)] = []
                try await fixture.withPhaseFeeder(cli, owner: owner) { writer in
                    try await fixture.onlyHolders([writer.identity])
                    let feed = MediaEpisodeFixture.packet.appendingPathComponent("v4l2-feed.py")
                        .path
                    let format = try await fixture.run(
                        cli,
                        "/usr/bin/python3",
                        ["-BI", feed, "inspect", label]
                    )
                    try mediaRequire(
                        MediaJSON.parse(Data(format.utf8))
                            == .object([
                                "fourcc": .string("YUYV"), "width": .integer(320),
                                "height": .integer(240), "discrete": .bool(true),
                            ]),
                        "Wrong raw input format"
                    )
                    let probe = try await fixture.run(
                        cli,
                        "/usr/bin/python3",
                        ["-BI", feed, "native-probe", label]
                    )
                    try mediaRequire(
                        ["EINVAL", "normalized to YUYV"].contains(
                            try MediaJSON.parse(Data(probe.utf8))["nativeH264S_FMT"].text
                        ),
                        "Expected the native GStreamer capture path"
                    )
                    try await fixture.awaitFreshInput(from: writer.identity)
                    for phase in 0...3 {
                        if phase > 0 {
                            try writer.advance(phase)
                            try fixture.event(["requestedPhase": phase])
                        }
                        try await fixture.observeRaw(
                            cli,
                            owner: owner,
                            writer: writer.identity,
                            phase: phase
                        )
                        guard phase == 0 || phase == 2 else { continue }
                        let name = fixture.name + (phase == 0 ? "-first" : "-second")
                        let dest = fixture.work.appendingPathComponent(name)
                        try FileManager.default.createDirectory(
                            at: dest,
                            withIntermediateDirectories: false
                        )
                        try await fixture.camera(cli, owner: owner, destination: dest)
                        try MediaJSON.object(["name": .string(name)]).store(
                            dest.appendingPathComponent("intent.json")
                        )
                        let start = try await fixture.data(
                            cli,
                            ["record", "--name", name, "--source", MediaEpisodeFixture.source]
                        )
                        try start.store(dest.appendingPathComponent("start.json"))
                        let id = try start["id"].text
                        try TelemetryEpisodeFixture.requireSafeID(id)
                        try mediaRequire(
                            start["name"] == .string(name)
                                && start["state"] == .string("recording"),
                            "Incorrect start receipt"
                        )
                        let producer = try fixture.producer(owner: owner)
                        try await fixture.onlyHolders([writer.identity, producer])
                        try await Task.sleep(for: .seconds(2))
                        try await fixture.onlyHolders([writer.identity, producer])
                        try await fixture.stop(cli, id: id, name: name)
                        try await fixture.onlyHolders([writer.identity], releasing: [producer])
                        let list = try await fixture.data(cli, ["episodes"])
                        let recorded = try list["episodes"].rows.filter { $0["id"] == .string(id) }
                            .only("finalized recording")
                        try mediaRequire(
                            list["in_progress"] == .array([])
                                && recorded["state"] == .string("complete")
                                && recorded["name"] == .string(name),
                            "Episode failed to finalize"
                        )
                        let manifest = try await fixture.download(cli, id: id, name: name, to: dest)
                        captures.append((id, dest, manifest))
                    }
                }
                try await fixture.idle()
                try #require(captures.count == 2 && captures[0].id != captures[1].id)
                let first = try await fixture.verifyBars(
                    cli,
                    owner: owner,
                    manifest: captures[0].manifest,
                    directory: captures[0].directory,
                    phase: 0
                )
                let second = try await fixture.verifyBars(
                    cli,
                    owner: owner,
                    manifest: captures[1].manifest,
                    directory: captures[1].directory,
                    phase: 2
                )
                try mediaRequire(
                    first["origin"].int + first["sealed"].int <= second["origin"].int,
                    "Second capture overlaps the first"
                )
                try MediaJSON.array([first, second]).store(
                    fixture.work.appendingPathComponent("verified.json")
                )
                try fixture.event(["completedPhase": "capture"])
            }
        #else
            Issue.record("Camera episode capture requires Linux")
        #endif
    }
}
