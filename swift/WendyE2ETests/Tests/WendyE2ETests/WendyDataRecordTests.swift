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
}
