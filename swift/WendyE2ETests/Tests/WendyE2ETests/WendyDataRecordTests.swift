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
    @Test(.enabled(if: TelemetryEpisodeFixture.available, "Requires a private managed Linux Agent on loopback"))
    func `records a telemetry episode and lists it after sealing`() async throws {
        let fixture = TelemetryEpisodeFixture()
        try await fixture.run { cli, started in
            try await fixture.stop(cli, started)
            let status: TelemetryEpisodeFixture.Status = try await fixture.json(cli, "status")
            try #require(status.reports_in_progress && (status.in_progress ?? []).isEmpty)
            let list: TelemetryEpisodeFixture.Inventory = try await fixture.json(cli, "episodes")
            try #require(list.in_progress.isEmpty && list.episodes.count == 1)
            let episode = try #require(list.episodes.first)
            #expect(episode.id == started.id && episode.name == started.name && episode.state == "complete")
        }
    }

    /**
     The operator records two episodes from the same camera. After the first
     recording stops, the camera is released and its input pattern changes.
     Both downloads must decode to their own observed patterns and retain
     the source identity, sample byte ranges, checksums and capture times.
     */
    @Test(.enabled(if: ProcessInfo.processInfo.environment["WENDY_E2E_CAMERA_EPISODES"] == "1",
                   "Requires the reserved virtual camera and private managed Linux Agent"))
    func `records and reopens a camera with distinct verified episode frames`() async throws {
        actor Preflight {
            private(set) var passed = false
            func markPassed() { passed = true }
        }
        let preflight = Preflight()
        let name = "e2e-camera-" + UUID().uuidString.lowercased()
        let tool = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
            .deletingLastPathComponent().deletingLastPathComponent().appendingPathComponent("Support/camera_episode_capture.py")
        let controller = "python3 -BI " + LocalCLIAssertions.quote(tool.path)
        let scenario = CLIAndAgentScenario(before: { cli, agent in
            try #require(cli.machine.isLocal && agent.machine.isLocal && cli.machine.os == .linux && agent.machine.os == .linux)
            try #require(WendyE2EEnvironment.isolation == .perTest && !WendyE2EEnvironment.parallel)
            try await cli.sh("\(controller) before \(name)")
            await preflight.markPassed()
        }, after: { cli, _ in
            guard await preflight.passed else { return }
            try await cli.sh("\(controller) after \(name)")
        })
        try await scenario.run(authenticated: false) { cli, _ in
            try await cli.sh("\(controller) capture \(name)")
        }
    }
}
