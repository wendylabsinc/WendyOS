#if os(Linux)
    import Foundation
    import Glibc
    import Testing
    import WendyE2ETesting

    struct TelemetryLiveObserver {
        let process: WendyE2ELiveProcess
        let label: String
        let directory: URL
        let identity: MediaEpisodeFixture.ProcessIdentity

        static let command = ["WENDY_RUN_NO_CLOUD_FALLBACK=1", "wendy", "--device", "127.0.0.1:50051", "--json", "device"]

        static func withObserver<Result: Sendable>(
            _ cli: WendyE2ESession, app: String, label: String, directory: URL, agentLog: URL,
            body: @Sendable (Self) async throws -> Result
        ) async throws -> Result {
            let log = try FileHandle(forReadingFrom: agentLog)
            defer { try? log.close() }
            let offset = try log.seekToEnd()
            return try await cli.withProcess(
                executable: "/usr/bin/env",
                arguments: command + ["telemetry-stream", "--app", app, "--logs", "--metrics", "--traces"],
                timeoutSeconds: 180
            ) { process in
                let identity = try MediaEpisodeFixture.identity(await process.pid)
                let observer = Self(process: process, label: label, directory: directory, identity: identity)
                let result: Result
                do {
                    try await process.closeStdin()
                    try await observer.waitFor("three Agent subscriptions") {
                        try log.seek(toOffset: offset)
                        return try TelemetrySubscriptions.connected(log.readToEnd() ?? Data())
                    }
                    result = try await body(observer)
                } catch {
                    do {
                        try await process.cleanup()
                        try await observer.saveTranscript()
                    } catch let cleanup {
                        Issue.record("Telemetry observer cleanup or transcript capture failed: \(cleanup)")
                    }
                    throw error
                }
                try await observer.saveTranscript()
                return result
            }
        }

        func requireRunning() throws {
            let fields = try MediaEpisodeFixture.processFields(identity.pid)
            guard Int64(fields[19]) == identity.birth, !["Z", "X"].contains(fields[0]) else {
                throw TelemetryStreamSignals.Invalid("Telemetry observer exited early: " + label)
            }
        }

        func waitFor(_ description: String, until ready: () async throws -> Bool) async throws {
            let deadline = ContinuousClock.now + .seconds(10)
            while .now < deadline {
                try requireRunning()
                if try await ready() { return }
                try await Task.sleep(for: .milliseconds(50))
            }
            throw TelemetryStreamSignals.Invalid("Timed out waiting for " + label + " " + description)
        }

        func waitForResponses(_ responses: [TelemetryStreamSignals.Digest], app: String, instance: String) async throws {
            try await waitFor("log, span, count and duration") {
                try await TelemetryStreamSignals.correlated(
                    Data(process.stdoutSnapshot()), app: app, instance: instance, responses: responses, final: false
                )
            }
        }

        /// Exercise both serving apps, then fetch the selected app's last two persisted logs.
        static func captureTraffic(
            _ cli: WendyE2ESession, apps: [HTTPAppFixture], instances: [String], observers: [Self]
        ) async throws -> [[TelemetryDigestRequest.Reply]] {
            var history = [[TelemetryDigestRequest.Reply](), [TelemetryDigestRequest.Reply]()]
            for index in [0, 1, 0, 1, 0] {
                let response = try await TelemetryDigestRequest.issue(
                    cli, app: apps[index], instance: instances[index], previous: history[index].map(\.digest)
                )
                history[index].append(response)
                try await observers[index].waitForResponses(history[index].map(\.digest), app: apps[index].app, instance: instances[index])
            }
            let replay = try await cli.run(
                executable: "/usr/bin/env",
                arguments: command + ["logs", "--app", apps[0].app, "--tail", "2", "--no-follow"],
                timeoutSeconds: 15, requireUTF8: true
            )
            let bytes = Data(replay.stdout.utf8)
            let directory = observers[0].directory
            try bytes.write(to: directory.appendingPathComponent("replay.jsonl"), options: .withoutOverwriting)
            try Data(replay.stderr.utf8).write(to: directory.appendingPathComponent("replay.stderr"), options: .withoutOverwriting)
            try replay.requireSuccess()
            try #require(replay.stderr.isEmpty)
            try TelemetryStreamSignals.verifyReplay(bytes, app: apps[0].app, responses: history[0].map(\.digest))
            return history
        }

        struct Exit: Codable, Sendable {
            let pid: Int32
            let exit: Int32
        }

        struct Capture: Sendable {
            let responses: [[TelemetryDigestRequest.Reply]]
            let observers: [Exit]
        }

        private func interrupt() async throws -> Exit {
            try requireRunning()
            let deadline = ContinuousClock.now + .seconds(6)
            try await process.interruptGroup(deadline: deadline)
            let result = try await process.wait(deadline: deadline)
            let stderr = try await process.stderrSnapshot()
            guard result.pid == identity.pid, result.isSuccess, stderr.isEmpty else {
                throw TelemetryStreamSignals.Invalid("Telemetry observer cancellation failed for " + label)
            }
            guard Glibc.kill(-identity.pid, 0) == -1, errno == ESRCH else {
                throw TelemetryStreamSignals.Invalid("Telemetry observer group still exists: " + label)
            }
            return Exit(pid: result.pid, exit: result.code)
        }

        static func capture(
            _ cli: WendyE2ESession, selected: HTTPAppFixture, peer: HTTPAppFixture,
            initial: [HTTPAppFixture.Response], directory: URL
        ) async throws -> Capture {
            let run = try #require(ProcessInfo.processInfo.environment["WENDY_E2E_RUN_DIR"])
            let agentLog = URL(fileURLWithPath: run).appendingPathComponent("managed-agent/stderr.log")
            return try await withObserver(cli, app: selected.app, label: "selected", directory: directory, agentLog: agentLog) { first in
                try await withObserver(cli, app: peer.app, label: "peer", directory: directory, agentLog: agentLog) { second in
                    let responses = try await captureTraffic(
                        cli, apps: [selected, peer], instances: initial.map(\.instance), observers: [first, second]
                    )
                    let selectedExit = try await first.interrupt()
                    let peerExit = try await second.interrupt()
                    return Capture(responses: responses, observers: [selectedExit, peerExit])
                }
            }
        }

        private func saveTranscript() async throws {
            try await Data(process.stdoutSnapshot()).write(
                to: directory.appendingPathComponent(label + ".jsonl"), options: .withoutOverwriting
            )
            try await Data(process.stderrSnapshot()).write(
                to: directory.appendingPathComponent(label + ".stderr"), options: .withoutOverwriting
            )
        }
    }
#endif
