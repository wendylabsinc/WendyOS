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

        @Test func enrollmentDispatchCannotBeRepeatedAfterAnUnknownResult() throws {
            var journal = DevCloudSignedJourney.Journal(
                name: "owned",
                privateState: "/stage/state",
                privateProjection: "/stage/cli/config.json"
            )
            let index = try journal.reserve(
                ["device", "enroll", "--name", "owned"],
                direct: true
            )
            let encoded = try JSONEncoder().encode(journal)
            var recovered = try JSONDecoder().decode(
                DevCloudSignedJourney.Journal.self,
                from: encoded
            )

            #expect(recovered.enrollmentDispatched)
            #expect(recovered.calls[index].pid == nil)
            #expect(recovered.calls[index].exit == nil)
            #expect(throws: AppTerminalError.self) {
                _ = try recovered.reserve(
                    ["device", "enroll", "--name", "owned"],
                    direct: true
                )
            }
            #expect(recovered.calls.count == 1)
        }

        @Test func retirementCheckDoesNotConsumeTheSingleRetirementDispatch() throws {
            var journal = DevCloudSignedJourney.Journal(
                name: "owned",
                privateState: "/stage/state",
                privateProjection: "/stage/cli/config.json"
            )
            let preflight = try journal.reserve(
                ["device", "unenroll", "--check", "--asset-id", "owned"],
                direct: true
            )
            #expect(!journal.retirementDispatched)
            let retirement = try journal.reserve(
                ["device", "unenroll", "--asset-id", "owned", "--yes"],
                direct: true
            )

            #expect(journal.retirementDispatched)
            #expect(preflight == 0 && retirement == 1)
            #expect(journal.calls[preflight].arguments.contains("--check"))
            #expect(journal.calls[retirement].arguments.contains("--yes"))
            #expect(throws: AppTerminalError.self) {
                _ = try journal.reserve(
                    ["device", "unenroll", "--asset-id", "owned", "--yes"],
                    direct: true
                )
            }
            #expect(journal.calls.count == 2)
        }

        @Test func stateRemovalWaitsForVerifiedOpenRestartAfterEnrollment() throws {
            var journal = DevCloudSignedJourney.Journal(
                name: "owned",
                privateState: "/stage/state",
                privateProjection: "/stage/cli/config.json"
            )
            #expect(journal.mayRemoveState)

            _ = try journal.reserve(["device", "enroll", "--name", "owned"], direct: true)
            #expect(!journal.mayRemoveState)

            journal.retired = true
            #expect(!journal.mayRemoveState)

            journal.restartedOpen = true
            #expect(journal.mayRemoveState)
        }

        @Test func journalRetainsReturnedCommandPIDAndExit() throws {
            var journal = DevCloudSignedJourney.Journal(
                name: "owned",
                privateState: "/stage/state",
                privateProjection: "/stage/cli/config.json"
            )
            let index = try journal.reserve(["device", "unenroll", "--check"], direct: true)
            journal.calls[index].pid = "812"
            journal.calls[index].exit = 7
            journal.calls[index].reapedAtNs = journal.calls[index].dispatchedAtNs + 1

            let encoded = try JSONEncoder().encode(journal)
            let recovered = try JSONDecoder().decode(
                DevCloudSignedJourney.Journal.self,
                from: encoded
            )
            #expect(recovered.calls.count == 1)
            #expect(recovered.calls[index].arguments == ["device", "unenroll", "--check"])
            #expect(recovered.calls[index].pid == "812")
            #expect(try #require(Int(recovered.calls[index].pid ?? "")) > 1)
            #expect(recovered.calls[index].exit == 7)
            #expect(recovered.calls[index].dispatchedAtNs > 0)
            #expect(
                try #require(recovered.calls[index].reapedAtNs)
                    >= recovered.calls[index].dispatchedAtNs
            )
        }
    }
#endif
