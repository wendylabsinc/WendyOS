#if os(Linux) || os(macOS)
    import Foundation
    import Testing
    import WendyE2ETesting

    @Suite struct DevCloudSignedJourneyControls {
        @Test func unknownDispatchRemainsConsumedAfterReadingJournal() throws {
            let enrollment = ["device", "enroll", "--name", "owned"]
            let preflight = ["device", "unenroll", "--check", "--asset-id", "owned"]
            let retirement = ["device", "unenroll", "--asset-id", "owned", "--yes"]
            for command in [enrollment, retirement] {
                var journal = DevCloudSignedJourney.Journal(
                    name: "owned",
                    privateState: "/stage/state",
                    privateProjection: "/stage/cli/config.json"
                )
                let index = try journal.reserve(preflight, direct: true)
                try #require(!journal.retirementDispatched && index == 0)
                let dispatched = try journal.reserve(command, direct: true)
                let saved = try JSONEncoder().encode(journal)
                var retained = try JSONDecoder().decode(
                    DevCloudSignedJourney.Journal.self,
                    from: saved
                )
                #expect(
                    retained.calls[dispatched].pid == nil && retained.calls[dispatched].exit == nil
                )
                #expect(throws: AppTerminalError.self) {
                    _ = try retained.reserve(command, direct: true)
                }
                #expect(retained.calls.count == 2 && !retained.retired)
            }
        }
    }
#endif
