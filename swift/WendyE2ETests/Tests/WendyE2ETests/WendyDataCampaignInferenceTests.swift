import Foundation
import Testing
import WendyE2ETesting

@Suite
struct `'wendy data campaign inference'` {
    /**
     A camera alternates between two annotated photographs. The CPU campaign
     records the person once per appearance, stops its worker while a second
     campaign records, and resumes detection with a new worker. Its episodes
     remain downloadable after removal, with matching pictures and boxes.
     */
    @Test(
        .enabled(
            if: ProcessInfo.processInfo.environment["WENDY_E2E_INFERENCE_CAMPAIGN"] == "1",
            "Requires the reserved camera, frozen CPU runtime and private Linux Agent"
        )
    )
    func
        `records annotated person detections and keeps the peer camera alive across disarm and rearm`()
        async throws
    {
        actor Preflight {
            private(set) var passed = false
            func markPassed() { passed = true }
        }
        let preflight = Preflight()
        let name = "e2e-infer-" + UUID().uuidString.lowercased()
        let tool = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
            .deletingLastPathComponent().deletingLastPathComponent().appendingPathComponent(
                "Support/inference_campaign.py"
            )
        let controller = "python3 -BI " + LocalCLIAssertions.quote(tool.path)
        let scenario = CLIAndAgentScenario(
            before: { cli, agent in
                try #require(
                    cli.machine.isLocal && agent.machine.isLocal && cli.machine.os == .linux
                        && agent.machine.os == .linux
                )
                try #require(
                    WendyE2EEnvironment.isolation == .perTest && !WendyE2EEnvironment.parallel
                )
                try await cli.sh("\(controller) before \(name)")
                await preflight.markPassed()
            },
            after: { cli, _ in
                guard await preflight.passed else { return }
                try await cli.sh("\(controller) after \(name)")
            }
        )
        try await scenario.run(authenticated: false) { cli, _ in
            try await cli.sh("\(controller) capture \(name)")
        }
    }
}
