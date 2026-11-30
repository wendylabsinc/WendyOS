import Foundation
import Testing
import WendyE2ETesting

extension TelemetryEpisodeFixture {
    private static let campaignCaptureSeconds = 10

    static func acceptsCampaignCaptureStop(_ episodeNanos: Int64) -> Bool {
        let requested = Duration.seconds(campaignCaptureSeconds)
        // Allow two one-second telemetry periods for capture startup and timer scheduling.
        // The Agent stamps this field before its post-capture drain.
        let window = requested...(requested + .seconds(2))
        return window.contains(.nanoseconds(episodeNanos))
    }

    struct CampaignPlan: Decodable, Equatable {
        struct Capture: Decodable, Equatable {
            let buffer, after_trigger: String
            let triggers: [[String: String]]
        }

        let name, revision, state: String
        let version: Int
        let sources: [[String: Bool]]
        let capture: Capture
        let upload, export: [String: String]
    }

    struct ListedCampaign: Decodable {
        let name, revision, state: String
    }

    struct CampaignStateChange: Decodable {
        let campaign: ListedCampaign
        let changed: Bool
    }

    struct RemovedCampaign: Decodable {
        let name, revision: String
        let sealed: Episode?
    }

    func withRedeployedCampaign(
        filePath: String = #filePath, function: String = #function, line: Int = #line,
        _ body: @Sendable (WendyE2ESession, CampaignPlan) async throws -> Void
    ) async throws {
        try await withPrivateStore(
            checkBaseline: { cli in
                let plans = try await listedCampaigns(cli)
                try #require(plans.isEmpty)
                let policy = try removedPolicyURL()
                try #require(!FileManager.default.fileExists(atPath: policy.path))
            },
            cleanup: cleanUpCampaign, filePath: filePath, function: function, line: line
        ) { cli in
            let original = try await deploy(cli, event: "machine_fault", state: "armed")
            let disarmed: CampaignStateChange = try await json(cli, "campaign disarm \(name)")
            try #require(disarmed.changed && disarmed.campaign.name == name)
            try #require(disarmed.campaign.state == "disarmed" && disarmed.campaign.revision == original.revision)
            let revised = try await deploy(cli, event: "commissioning_fault", state: "disarmed")
            try #require(revised.revision != original.revision)
            try await body(cli, revised)
        }
    }

    func listedCampaigns(_ cli: WendyE2ESession) async throws -> [ListedCampaign] {
        struct Listing: Decodable { let campaigns: [ListedCampaign]? }
        let listing: Listing = try await json(cli, "campaign list")
        return listing.campaigns ?? []
    }

    func waitForSealedCampaignEpisode(_ cli: WendyE2ESession, episode: Episode) async throws {
        let deadline = ContinuousClock.now + .seconds(45)
        repeat {
            // Bound each real CLI call as well as the polling interval.
            let inventory = try await cli.sh("timeout --kill-after=1s 5s " + command("episodes")) { result in
                try result.requireSuccess()
                return try JSONDecoder().decode(Inventory.self, from: Data(result.stdout.utf8))
            }
            if let sealed = inventory.episodes.first(where: { $0.id == episode.id }) {
                try #require(sealed.name == name && sealed.state == "complete")
                try #require(inventory.in_progress.isEmpty && inventory.episodes.count == 1)
                return
            }
            let active = try #require(inventory.in_progress.first)
            try #require(inventory.in_progress.count == 1 && active.id == episode.id && active.name == name)
            try #require(active.campaign_name == name && active.trigger_reason == "commissioning")
            try #require(active.sources?.sorted() == ["applications", "telemetry"])
            try await Task.sleep(for: .seconds(1))
        } while ContinuousClock.now < deadline
        throw NSError(domain: "TelemetryEpisodeFixture", code: 1, userInfo: [
            NSLocalizedDescriptionKey: "Campaign \(name) did not automatically seal episode \(episode.id) within the polling window."
        ])
    }

    private func deploy(_ cli: WendyE2ESession, event: String, state: String) async throws -> CampaignPlan {
        let path = "\(name)/campaign.yaml"
        let work = URL(fileURLWithPath: try #require(cli.workingDirectory))
        let yaml = """
            version: 1
            name: \(name)
            sources:
              - telemetry: true
            capture:
              buffer: 0s
              after_trigger: \(Self.campaignCaptureSeconds)s
              triggers:
                - event: \(event)
            upload:
              when: manual
            export:
              annotation: none
            """
        try Data(yaml.utf8).write(to: work.appendingPathComponent(path), options: .atomic)
        let plan: CampaignPlan = try await json(cli, "campaign deploy \(path) --skip-cloud-registration")
        try #require(plan.name == name && plan.state == state && !plan.revision.isEmpty)
        try #require(plan.version == 1 && plan.sources == [["telemetry": true]])
        try #require(plan.capture.buffer == "0s" && plan.capture.after_trigger == "\(Self.campaignCaptureSeconds)s")
        try #require(plan.capture.triggers == [["event": event]])
        try #require(plan.upload == ["when": "manual"] && plan.export == ["annotation": "none"])
        let inspected: CampaignPlan = try await json(cli, "campaign inspect \(name)")
        try #require(inspected == plan)
        return plan
    }

    private func cleanUpCampaign(_ cli: WendyE2ESession) async throws {
        var removalError: (any Error)?
        do {
            let plans = try await listedCampaigns(cli)
            let owned = plans.filter { $0.name == name }
            try #require(owned.count <= 1)
            if let plan = owned.first {
                let episodes: Inventory = try await json(cli, "episodes")
                let active = episodes.in_progress
                try #require(active.count <= 1 && active.allSatisfy { $0.name == name && $0.campaign_name == name })
                // Only a failed test with its own recording in progress needs force.
                let force = active.isEmpty ? "" : " --force"
                let removed: RemovedCampaign = try await json(cli, "campaign remove \(name)\(force)")
                try #require(removed.name == name && removed.revision == plan.revision)
            }
            let remaining = try await listedCampaigns(cli)
            try #require(remaining.isEmpty)
        } catch {
            Issue.record("Cleanup of exact campaign \(name) failed: \(error)")
            removalError = error
        }
        let inventory: Inventory = try await json(cli, "episodes")
        try await deleteFinalizedEpisodes(cli, inventory: inventory)
        if let removalError { throw removalError }

        // Remove keeps the upload policy for surviving episodes. Only retire our
        // private fixture record after both the plan and its episodes are gone.
        let policy = try removedPolicyURL()
        if FileManager.default.fileExists(atPath: policy.path) {
            struct KeptPolicy: Decodable {
                let name: String
                let upload: [String: String]
            }
            let values = try policy.resourceValues(forKeys: [.isRegularFileKey, .isSymbolicLinkKey])
            try #require(values.isRegularFile == true && values.isSymbolicLink != true)
            let record = try JSONDecoder().decode(KeptPolicy.self, from: Data(contentsOf: policy))
            try #require(record.name == name && record.upload["when"] == "manual")
            try FileManager.default.removeItem(at: policy)
        }
    }

    private func removedPolicyURL() throws -> URL {
        let attempt = try #require(WendyE2EEnvironment.runDirectory)
        return URL(fileURLWithPath: attempt)
            .appendingPathComponent("managed-agent/config/campaigns/removed/\(name).json")
    }
}
