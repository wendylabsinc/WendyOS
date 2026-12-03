import Foundation
import Testing
import WendyE2ETesting

@Suite
struct `'wendy data campaign deploy'` {
    let scenario = CLIAndAgentScenario()

    /**
     A camera source's `capture.store` decides what an episode keeps of its
     continuous recording: `video` (the default) keeps the video, `frames`
     keeps the camera's whole frames, and `both` keeps the two. A triggered
     campaign seals an episode holding the matching files for each value.
     */
    @Test(
        .disabled(
            "DEVICE: episode files per 'capture.store' value need a WendyOS device with a camera attached; no host-only fixture."
        )
    )
    func `keeps the episode files that a camera 'capture.store' states`() async throws {
        // TODO: enable with a device-bound camera fixture.
    }

    /**
     Deploying an edited collection plan stores its new revision and preserves
     the operator's disarmed state. Inspect and list identify the revised plan.
     A manual trigger is refused while disarmed and creates no episode.
     */
    @Test(.enabled(if: TelemetryEpisodeFixture.available, "Requires a private managed Linux Agent on loopback"))
    func `keeps an edited offline telemetry campaign disarmed across redeployment`() async throws {
        let fixture = TelemetryEpisodeFixture()
        try await fixture.withRedeployedCampaign { cli, plan in
            let plans = try await fixture.listedCampaigns(cli)
            let listed = try #require(plans.first)
            try #require(plans.count == 1 && listed.name == plan.name)
            try #require(listed.revision == plan.revision && listed.state == "disarmed")
            try await cli.sh("exec " + fixture.command("campaign trigger \(plan.name) --reason commissioning")) { result in
                let exit = try #require(result.status.exitCode)
                try #require(exit != 0 && result.readableStderr.contains("campaign \(plan.name) is disarmed"))
            }
            let inventory: TelemetryEpisodeFixture.Inventory = try await fixture.json(cli, "episodes")
            try #require(inventory.episodes.isEmpty && inventory.in_progress.isEmpty)
        }
    }
}
