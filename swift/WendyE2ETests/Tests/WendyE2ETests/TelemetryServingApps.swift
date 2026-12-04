import Foundation
import WendyE2ETesting

#if os(Linux)
    import Testing
#endif

enum TelemetryServingApps {
    static func verifyInjection(_ entries: [String], app: String, receiver: UInt16) throws {
        for (key, value) in [
            ("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:\(receiver)"),
            ("OTEL_EXPORTER_OTLP_PROTOCOL", "grpc"),
            ("OTEL_SERVICE_NAME", app + "_web"),
            ("OTEL_RESOURCE_ATTRIBUTES", "wendy.app.name=" + app),
        ] {
            guard entries.filter({ $0.hasPrefix(key + "=") }) == [key + "=" + value] else {
                throw TelemetryStreamSignals.Invalid("Incorrect injected " + key + " for " + app)
            }
        }
    }

    static func runningTasks(_ table: String) throws -> [String: Int32] {
        let rows = table.split(whereSeparator: \.isNewline).map { $0.split(whereSeparator: \.isWhitespace) }
        guard rows.first == ["TASK", "PID", "STATUS"] else { throw TelemetryStreamSignals.Invalid("Invalid task header") }
        var tasks: [String: Int32] = [:]
        for row in rows.dropFirst() {
            guard row.count == 3, row[2] == "RUNNING", let pid = Int32(row[1]), pid > 0,
                tasks.updateValue(pid, forKey: String(row[0])) == nil
            else { throw TelemetryStreamSignals.Invalid("Invalid or duplicate task") }
        }
        return tasks
    }

    #if os(Linux)
        private static func identities(
            _ cli: WendyE2ESession, apps: [HTTPAppFixture], receiver: UInt16
        ) async throws -> [[Int64]] {
            let listing = try await cli.run(
                executable: "ctr",
                arguments: ["--address", "/run/containerd/containerd.sock", "-n", "default", "tasks", "list"],
                timeoutSeconds: 5, requireUTF8: true
            )
            try listing.requireSuccess()
            let tasks = try runningTasks(listing.stdout)
            return try apps.map { app in
                let pid = try #require(tasks[app.app + "_web"])
                let original = try MediaEpisodeFixture.identity(pid)
                try verifyInjection(MediaEpisodeFixture.args("/proc/\(pid)/environ"), app: app.app, receiver: receiver)
                try #require(try MediaEpisodeFixture.identity(pid) == original)
                return original.receipt
            }
        }

        private static func readyFields(_ r: HTTPAppFixture.Response) -> [String: Any] {
            ["app": r.app, "instance": r.instance, "requests": r.requests, "version": r.version,
             "burstBytesPerStream": r.burstBytesPerStream]
        }

        static func observe(_ cli: WendyE2ESession, selected: HTTPAppFixture, peer: HTTPAppFixture) async throws {
            let apps = [selected, peer]
            let directory = try #require(cli.recorder?.testDirectoryPath)
            let port = try #require(ProcessInfo.processInfo.environment["WENDY_E2E_TELEMETRY_GRPC_PORT"].flatMap(UInt16.init))
            let initial = [
                try await DashboardRuntime.request(selected, using: cli, retry: true),
                try await DashboardRuntime.request(peer, using: cli, retry: true),
            ]
            try #require(selected.app != peer.app && selected.port != peer.port && initial[0].instance != initial[1].instance)
            let before = try await identities(cli, apps: apps, receiver: port)

            let driver = HTTPAppFixture.supportDirectory.appendingPathComponent("telemetry_stream.py").path
            let capture = try await cli.run(
                executable: "python3",
                arguments: ["-I", driver, selected.app, String(selected.port), initial[0].instance,
                            peer.app, String(peer.port), initial[1].instance, directory],
                timeoutSeconds: 180, requireUTF8: true
            )
            try capture.requireSuccess()
            let line = try #require(capture.stdout.split(separator: "\n").last)
            let after = try await identities(cli, apps: apps, receiver: port)
            try #require(after == before)
            let final = [
                try await DashboardRuntime.request(selected, using: cli),
                try await DashboardRuntime.request(peer, using: cli),
            ]
            for (first, last) in zip(initial, final) {
                try #require(last.instance == first.instance && last.requests > first.requests)
            }

            var receipt = try #require(try JSONSerialization.jsonObject(with: Data(line.utf8)) as? [String: Any])
            receipt["apps"] = apps.map(\.app)
            receipt["initialTasks"] = before
            receipt["finalTasks"] = after
            receipt["initialHTTP"] = initial.map(readyFields)
            receipt["finalHTTP"] = final.map(readyFields)
            let root = URL(fileURLWithPath: directory)
            let file = root.appendingPathComponent("telemetry-receipt.json")
            try JSONSerialization.data(withJSONObject: receipt, options: [.sortedKeys]).write(to: file, options: .withoutOverwriting)
            try await cli.sh("printf 'Final telemetry receipt ' && cat " + HTTPAppFixture.quote(file.path) + " && echo")
            try TelemetryStreamSignals.verifyRecording(root)
        }
    #endif
}
