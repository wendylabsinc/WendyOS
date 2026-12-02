#if os(Linux)
    import Foundation
    import Testing
    import WendyE2ETesting

    @Suite struct MediaEpisodeCancellationControl {
        /// Cancel from outside the running scenario only after its recording started. The
        /// after hook must stop and delete that exact recording and release the camera.
        @Test(
            .enabled(
                if: ProcessInfo.processInfo.environment["WENDY_E2E_CAMERA_CANCEL_CONTROL"] == "1",
                "Requires the reserved virtual camera and managed Linux Agent"
            )
        )
        func cancellationRestoresOwnedRecording() async throws {
            let fixture = try MediaEpisodeFixture()
            let (started, observed) = AsyncStream<Void>.makeStream()
            let scenario = CLIAndAgentScenario(
                before: { try await fixture.before($0, agent: $1) },
                after: { cli, _ in
                    try fixture.event(["afterTaskWasCancelled": Task.isCancelled])
                    try await fixture.after(cli)
                }
            )
            let run = Task {
                defer { observed.finish() }
                try await scenario.run(authenticated: false) { cli, _ in
                    let owner = try await fixture.owner(cli)
                    try await fixture.withPhaseFeeder(cli, owner: owner) { writer in
                        let name = fixture.name + "-first"
                        let dest = fixture.work.appendingPathComponent(name)
                        try FileManager.default.createDirectory(
                            at: dest,
                            withIntermediateDirectories: false
                        )
                        try await fixture.camera(cli, owner: owner, destination: dest)
                        try MediaJSON.object(["name": .string(name)]).store(
                            dest.appendingPathComponent("intent.json")
                        )
                        let receipt = try await fixture.data(
                            cli,
                            ["record", "--name", name, "--source", MediaEpisodeFixture.source],
                            receipt: dest.appendingPathComponent("start.json")
                        )
                        try TelemetryEpisodeFixture.requireSafeID(receipt["id"].text)
                        try mediaRequire(
                            receipt["name"] == .string(name)
                                && receipt["state"] == .string("recording"),
                            "Wrong cancellation target"
                        )
                        let producer = try fixture.producer(owner: owner)
                        try await fixture.onlyHolders([writer.identity, producer])
                        observed.yield(())
                        try await Task.sleep(for: .seconds(30))
                        throw MediaEvidenceError("Expected external cancellation of live recording")
                    }
                }
            }
            var iterator = started.makeAsyncIterator()
            let active = await iterator.next() != nil
            if active { run.cancel() }
            do {
                try await run.value
                throw MediaEvidenceError("Recording unexpectedly finished without cancellation")
            } catch is CancellationError {
                try mediaRequire(active, "Cancelled before an owned recording existed")
            }
            let result = try MediaJSON.read(fixture.work.appendingPathComponent("cleanup.json"))
            try mediaRequire(
                result["owner"] == MediaJSON.read(fixture.marker)
                    && result["episodes"] == .array([])
                    && result["holders"] == .array([]),
                "Cancellation returned before cleanup"
            )
            let events = try MediaJSON.lines(fixture.work.appendingPathComponent("events.jsonl"))
            try mediaRequire(
                events.contains { $0["afterTaskWasCancelled"] == .bool(true) },
                "After hook did not run in the cancelled scenario"
            )
        }
    }
#endif
