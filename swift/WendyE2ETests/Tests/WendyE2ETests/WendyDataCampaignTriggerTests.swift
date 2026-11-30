import Foundation
import Testing
import WendyE2ETesting

@Suite
struct `'wendy data campaign trigger'` {
    /**
     After the operator arms the revised plan, a manual trigger records telemetry
     for the configured ten-second window and seals the episode automatically.
     Removing the plan keeps that specific episode inspectable and downloadable
     with its original trigger, campaign revision and verified telemetry samples.
     */
    @Test(.enabled(if: TelemetryEpisodeFixture.available, "Requires a private managed Linux Agent on loopback"))
    func `keeps the automatically sealed episode after removing its offline telemetry campaign`() async throws {
        let fixture = TelemetryEpisodeFixture()
        try await fixture.withRedeployedCampaign { cli, plan in
            let armed: TelemetryEpisodeFixture.CampaignStateChange = try await fixture.json(cli, "campaign arm \(plan.name)")
            try #require(armed.changed && armed.campaign.state == "armed")
            try #require(armed.campaign.name == plan.name && armed.campaign.revision == plan.revision)
            let episode: TelemetryEpisodeFixture.Episode = try await fixture.json(cli, "campaign trigger \(plan.name) --reason commissioning")
            try #require(episode.name == plan.name && episode.state == "recording")
            try TelemetryEpisodeFixture.requireSafeID(episode.id)
            try await fixture.waitForSealedCampaignEpisode(cli, episode: episode)

            let removed: TelemetryEpisodeFixture.RemovedCampaign = try await fixture.json(cli, "campaign remove \(plan.name)")
            try #require(removed.name == plan.name && removed.revision == plan.revision && removed.sealed == nil)
            let remaining = try await fixture.listedCampaigns(cli)
            try #require(remaining.isEmpty)
            let data = try await fixture.inspect(cli, episode: episode)
            let manifest = try JSONDecoder().decode(SealedCampaignEpisode.self, from: data)
            try #require(manifest.trigger.reason == "commissioning" && manifest.trigger.expression == "manual")
            try #require(manifest.trigger.campaign_name == plan.name && manifest.trigger.campaign_revision == plan.revision)
            try #require(TelemetryEpisodeFixture.acceptsCampaignCaptureStop(manifest.capture_stopped_episode_nanos))
            try #require(manifest.upload.state == "pending" && (manifest.upload.attempts ?? 0) == 0)
            try #require(manifest.labeling.destination == "none")
            try await fixture.download(cli, episode: episode, to: "complete", includesApplicationRecords: true)
        }
    }

    private struct SealedCampaignEpisode: Decodable {
        struct Trigger: Decodable {
            let campaign_name, campaign_revision, reason, expression: String
        }
        struct Upload: Decodable {
            let state: String
            let attempts: Int?
        }
        struct Labeling: Decodable {
            let destination: String
        }
        let trigger: Trigger
        let upload: Upload
        let labeling: Labeling
        let capture_stopped_episode_nanos: Int64
    }
}
