import Foundation
import Testing
import WendyE2ETesting

extension TelemetryEpisodeFixture {
    private static let campaignCaptureSeconds = 10

    struct CampaignPlan: Decodable, Equatable {
        struct Capture: Decodable, Equatable {
            let drain: String?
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

    func listedCampaigns(_ cli: WendyE2ESession) async throws -> [ListedCampaign] {
        struct Listing: Decodable { let campaigns: [ListedCampaign]? }
        let listing: Listing = try await json(cli, "campaign list")
        return listing.campaigns ?? []
    }

    func deploy(
        _ cli: WendyE2ESession, event: String, state: String, buffer: String = "0s", drain: String? = nil
    ) async throws -> CampaignPlan {
        let path = "\(name)/campaign.yaml"
        let work = URL(fileURLWithPath: try #require(cli.workingDirectory))
        let yaml = """
            version: 1
            name: \(name)
            sources:
              - telemetry: true
            capture:
              buffer: \(buffer)\(drain.map { "\n  drain: \($0)" } ?? "")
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
        try #require(plan.capture.buffer == buffer && plan.capture.after_trigger == "\(Self.campaignCaptureSeconds)s")
        if let drain { try #require(plan.capture.drain == drain) }
        try #require(plan.capture.triggers == [["event": event]])
        try #require(plan.upload == ["when": "manual"] && plan.export == ["annotation": "none"])
        let inspected: CampaignPlan = try await json(cli, "campaign inspect \(name)")
        try #require(inspected == plan)
        return plan
    }
}
