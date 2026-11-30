import Foundation
import Testing
import WendyE2ETesting

@Suite
struct `'wendy doctor'` {
    /**
     Doctor checks a serving Compose project, its Docker tools and its explicitly
     selected local Agent. A broken manifest, disconnected Docker socket and
     unreachable device each identify the failing check. Restoring the inputs
     restores a healthy report. Neither report format exposes fixture details,
     executes a hook, changes Docker inventory or replaces the serving app.
     */
    @Test(.enabled(if: managedHTTPAppTestsEnabled
        && ProcessInfo.processInfo.environment["WENDY_E2E_SOURCE_BUILD"] == "true"))
    func `diagnoses a serving project and recovers from isolated setup failures`() async throws {
        try #require(!WendyE2EEnvironment.parallel)
        try await HTTPAppFixture.runDirect { cli, _ in
            try await HTTPAppFixture.withComposeApp(cli: cli) { app in
                let before = try await app.response(cli)
                let instance = try #require(UUID(uuidString: before.instance))
                let inventory = try await app.inventory(cli)
                try app.requireState(inventory, "RUNNING", expectedVersion: nil)

                let script = HTTPAppFixture.supportDirectory.appendingPathComponent("doctor.py").path
                try await cli.sh("python3 -IB \(HTTPAppFixture.quote(script)) \(app.app)")

                let after = try await app.response(cli, retryStartup: false)
                #expect(UUID(uuidString: after.instance) == instance)
                #expect(after.requests > before.requests)
                #expect(try await app.inventory(cli).sorted { $0.name < $1.name }
                    == inventory.sorted { $0.name < $1.name })
            }
        }
    }
}
