import Foundation
import Testing
import WendyE2ETesting

@Suite
struct `'wendy data export-stream'` {
    /**
     A deployed app commits a three-sample batch, retries the identical packet,
     then attempts to reuse its ID with different valid content. The operator can
     export the original record twice and reclaim it to a verified file. A later
     record stays exportable after removing the app and its recording sockets.
     */
    @Test(.enabled(if: ProcessInfo.processInfo.environment["WENDY_E2E_APPLICATION_RECORDING"] == "true",
                   "Requires a private Linux container runtime and its wrapper-managed Agent"))
    func `exports and reclaims a durable application recording by stream identity`() async throws {
        let fixture = ApplicationRecordingFixture()
        let scenario = CLIAndAgentScenario(
            before: { cli, agent in try await fixture.prepare(cli, agent: agent) },
            after: { cli, _ in try await fixture.cleanUp(cli) }
        )
        try await scenario.run(authenticated: false) { cli, _ in
            try await fixture.deploy(cli)
            try await fixture.send(cli, phase: "first", acknowledgements: ["COMMITTED", "DUPLICATE", "REJECTED"])
            try await fixture.export(cli, file: "plain.wdr", phase: "first")
            try await fixture.refuseExistingOutput(cli)
            try await fixture.export(cli, file: "reclaimed.wdr", phase: "first", reclaim: true)
            try await fixture.expectEmpty(cli)
            try await fixture.send(cli, phase: "newest", acknowledgements: ["COMMITTED"])
            try await fixture.removeApp(cli)
            try await fixture.export(cli, file: "after-removal.wdr", phase: "newest")
            try await fixture.export(cli, file: "final.wdr", phase: "newest", reclaim: true)
            try await fixture.expectEmpty(cli, final: true)
        }
    }
}
