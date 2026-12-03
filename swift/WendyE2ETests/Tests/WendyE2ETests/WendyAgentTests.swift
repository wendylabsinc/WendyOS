import Foundation
import Testing
import WendyE2ETesting

@Suite
struct `'wendy-agent'` {
    /**
     Gracefully stopping and restarting the Agent preserves a deployed campaign's plan,
     revision and disarmed state. The replacement refuses to trigger that campaign,
     and no episode appears. Both processes serve the same private device endpoint
     and finish normal shutdown.
     */
    @Test(.enabled(if: ProcessInfo.processInfo.environment["WENDY_E2E_AGENT_LIFECYCLE"] == "true"))
    func `preserves a disarmed campaign across a graceful restart`() async throws {
        let agent = AgentLifecycleFixture()
        let campaign = TelemetryEpisodeFixture()
        let scenario = CLIAndAgentScenario(
            before: { cli, _ in try await agent.prepare(cli) },
            after: { cli, _ in try await agent.clean(cli) }
        )
        try await scenario.run(authenticated: false, ownsAgentLifecycle: true) { cli, _ in
            try await agent.start(cli)
            try #require(try await campaign.listedCampaigns(cli).isEmpty)
            try await Self.requireNoEpisodes(campaign, cli)
            try await cli.sh("mkdir " + campaign.name)
            let deployed = try await campaign.deploy(cli, event: "commissioning_fault", state: "armed")
            let change: TelemetryEpisodeFixture.CampaignStateChange = try await campaign.json(cli, "campaign disarm " + campaign.name)
            try #require(change.changed && change.campaign.name == deployed.name)
            try #require(change.campaign.state == "disarmed" && change.campaign.revision == deployed.revision)
            let saved: TelemetryEpisodeFixture.CampaignPlan = try await campaign.json(cli, "campaign inspect " + campaign.name)
            try #require(saved.revision == deployed.revision && saved.name == deployed.name && saved.state == "disarmed")
            try #require(saved.version == deployed.version && saved.sources == deployed.sources)
            try #require(saved.capture == deployed.capture && saved.upload == deployed.upload && saved.export == deployed.export)
            try await agent.stop(cli)

            try await agent.start(cli)
            let plans = try await campaign.listedCampaigns(cli)
            try #require(plans.count == 1 && plans[0].name == saved.name)
            try #require(plans[0].revision == saved.revision && plans[0].state == "disarmed")
            let restored: TelemetryEpisodeFixture.CampaignPlan = try await campaign.json(cli, "campaign inspect " + campaign.name)
            try #require(restored == saved)
            try await Self.requireNoEpisodes(campaign, cli)
            try await cli.sh(campaign.command("campaign trigger \(campaign.name) --reason commissioning")) { result in
                let exit = try #require(result.status.exitCode)
                try #require(exit != 0 && result.readableStderr.contains("campaign \(campaign.name) is disarmed"))
            }
            try await Self.requireNoEpisodes(campaign, cli)
            try await agent.stop(cli)
        }
    }

    private static func requireNoEpisodes(_ fixture: TelemetryEpisodeFixture, _ cli: WendyE2ESession) async throws {
        let inventory: TelemetryEpisodeFixture.Inventory = try await fixture.json(cli, "episodes")
        try #require(inventory.episodes.isEmpty && inventory.in_progress.isEmpty)
    }
}
