#if os(Linux)
    import Foundation
    import Testing
    import WendyE2ETesting

    @Suite struct ManagedResourceOwnershipTests {
        @Test(.enabled(if: managedHTTPAppTestsEnabled))
        func rejectsCollisionsForeignReceiptsAndReplacedDirectory() async throws {
            let scenario = CLIAndAgentScenario(
                before: try HTTPAppFixture.managedAgentVerification()
            )
            try await scenario.run(authenticated: false) { cli, agent in
                let app = "e2e-res-" + UUID().uuidString.lowercased()
                func project(_ token: String) throws -> LocalResourceProject {
                    try LocalResourceProject(
                        cli,
                        name: "python-resources",
                        app: app,
                        owner: token,
                        selector: agent.machine.address,
                        root: "/unused",
                        managed: true
                    )
                }
                let owned = try project(String(repeating: "a", count: 32))
                let other = try project(String(repeating: "b", count: 32))
                try owned.claim(cli)
                try owned.requireOwned(cli)
                #expect(throws: (any Error).self) { try other.claim(cli) }
                #expect(try !other.owned(cli))
                #expect(throws: (any Error).self) { try other.release(cli) }
                let fm = FileManager.default
                let receipt = owned.work.appendingPathComponent("owner.json")
                let data = try Data(contentsOf: receipt)
                let old = owned.work.appendingPathExtension("original")
                try fm.moveItem(at: owned.work, to: old)
                try fm.createDirectory(at: owned.work, withIntermediateDirectories: false)
                try data.write(to: receipt)
                #expect(throws: (any Error).self) { try owned.release(cli) }
                #expect(try Data(contentsOf: receipt) == data)
                try fm.removeItem(at: receipt)
                try fm.createSymbolicLink(
                    at: receipt,
                    withDestinationURL: old.appendingPathComponent("owner.json")
                )
                #expect(throws: (any Error).self) { try owned.release(cli) }
                try fm.removeItem(at: receipt)
                try fm.removeItem(at: owned.work)
                try fm.moveItem(at: old, to: owned.work)
                try owned.release(cli)
                #expect(!fm.fileExists(atPath: owned.work.path))
            }
        }
    }
#endif
