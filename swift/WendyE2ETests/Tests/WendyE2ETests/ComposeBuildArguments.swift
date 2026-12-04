import Foundation
import WendyE2ETesting

/// Run the same real two-service build with recipe defaults and repeated CLI arguments.
enum ComposeBuildArguments {
    static let defaults = ["greeter": "welcome", "reporter": "report"]
    static let override = "rc 2,a=b"
    static let ctr = ["ctr", "--address", "/run/containerd/containerd.sock", "-n", "default"]

    static func prepare(at project: URL, app: String, ports: [String: Int]) throws {
        let support = HTTPAppFixture.supportDirectory
        var services: [String: Any] = [:]
        for (role, initial) in defaults {
            guard let port = ports[role] else {
                throw AppTerminalError("Missing Compose port for " + role)
            }
            let context = project.appendingPathComponent(role)
            try FileManager.default.createDirectory(at: context, withIntermediateDirectories: false)
            let payload = role + ".py"
            try FileManager.default.copyItem(
                at: support.deletingLastPathComponent().appendingPathComponent(
                    "compose-hello/" + role + "/" + payload
                ),
                to: context.appendingPathComponent(payload)
            )
            try FileManager.default.copyItem(
                at: support.appendingPathComponent("main.py"),
                to: context.appendingPathComponent("main.py")
            )
            let entry =
                "python3 -u \(payload) && export E2E_HTTP_VERSION=\"\(role):$(cat /app/release)\" && exec python3 -u main.py"
            let command = String(
                decoding: try JSONEncoder().encode(["sh", "-ec", entry]),
                as: UTF8.self
            )
            let recipe = """
                FROM \(HTTPAppFixture.prebuiltImage)
                WORKDIR /app
                COPY \(payload) main.py ./
                ARG RELEASE
                RUN printf %s "$RELEASE" > /app/release
                CMD \(command)

                """
            try Data(recipe.utf8).write(
                to: context.appendingPathComponent("Dockerfile.release"),
                options: .withoutOverwriting
            )
            services[role] =
                [
                    "build": [
                        "context": "./" + role, "dockerfile": "Dockerfile.release",
                        "args": ["RELEASE": initial],
                    ] as [String: Any],
                    "network_mode": "host", "environment": ["E2E_HTTP_PORT": String(port)],
                ] as [String: Any]
        }
        try JSONSerialization.data(
            withJSONObject: ["services": services],
            options: [.sortedKeys, .withoutEscapingSlashes]
        )
        .write(to: project.appendingPathComponent("compose.yml"), options: .withoutOverwriting)
        try JSONEncoder().encode(["appId": app, "version": "1.0.0"])
            .write(to: project.appendingPathComponent("wendy.json"), options: .withoutOverwriting)
    }

    struct Process: Equatable, Codable {
        let pid: Int
        let birth: UInt64
        let instance: UUID
        let version: String
    }

    struct Service: Codable {
        let process: Process
        let image: String
        let release: Data
    }

    static func verify(_ services: [String: Service], expected: [String: String]) throws {
        guard Set(services.keys) == Set(defaults.keys), Set(expected.keys) == Set(defaults.keys)
        else {
            throw AppTerminalError("Incorrect Compose service membership")
        }
        for (role, record) in services {
            let value = expected[role]!
            guard record.release == Data(value.utf8), record.process.version == role + ":" + value
            else { throw AppTerminalError("Incorrect baked bytes or HTTP version for " + role) }
        }
        guard Set(services.values.map(\.image)).count == services.count,
            Set(services.values.map(\.process.pid)).count == services.count,
            Set(services.values.map(\.process.instance)).count == services.count
        else { throw AppTerminalError("Compose services share an image or process") }
    }

    static func verifyRebuilt(_ second: [String: Service], after first: [String: Service]) throws {
        for role in defaults.keys {
            guard let old = first[role], let new = second[role], old.image != new.image,
                (old.process.pid, old.process.birth) != (new.process.pid, new.process.birth),
                old.process.instance != new.process.instance
            else {
                throw AppTerminalError(
                    "Compose redeploy retained image, task or process for " + role
                )
            }
        }
    }

    static func tasks(_ text: String, app: String, roles: Set<String>) throws -> [String: Int] {
        let rows = text.split(separator: "\n").map { $0.split(whereSeparator: \.isWhitespace) }
        guard rows.first == ["TASK", "PID", "STATUS"] else {
            throw AppTerminalError("Missing ctr task table")
        }
        var result: [String: Int] = [:]
        for row in rows.dropFirst() {
            guard row.count == 3, row[0] != app else {
                throw AppTerminalError("Invalid grouped task table")
            }
            guard row[0].hasPrefix(app + "_") else { continue }
            let role = String(row[0].dropFirst(app.count + 1))
            guard row[2] == "RUNNING", let pid = Int(row[1]), pid > 1, result[role] == nil
            else { throw AppTerminalError("Invalid Compose task for " + role) }
            result[role] = pid
        }
        guard Set(result.keys) == roles, Set(result.values).count == roles.count else {
            throw AppTerminalError("Incorrect running service set")
        }
        return result
    }

    struct Info: Decodable {
        let ID: String
        let Image: String
        let Labels: [String: String]
    }

    static func image(info: Info, rows: String, app: String, role: String) throws -> String {
        let ref = "localhost:5000/" + app + "-" + role + ":latest"
        guard info.ID == app + "_" + role, info.Image == ref, info.Labels["sh.wendy/app.id"] == app,
            info.Labels["sh.wendy/service"] == role
        else { throw AppTerminalError("Unexpected container image or labels for " + role) }
        let matches = rows.split(separator: "\n").dropFirst().map {
            $0.split(whereSeparator: \.isWhitespace)
        }.filter { $0.first == Substring(ref) }
        guard matches.count == 1, matches[0].count >= 3 else {
            throw AppTerminalError("Missing or duplicate image reference " + ref)
        }
        let digest = String(matches[0][2])
        guard digest.range(of: #"^sha256:[0-9a-f]{64}$"#, options: .regularExpression) != nil else {
            throw AppTerminalError("Invalid digest for " + ref)
        }
        return digest
    }

    private static func output(_ cli: WendyE2ESession, _ argv: [String]) async throws -> String {
        let result = try await cli.run(
            executable: "/usr/bin/env",
            arguments: argv,
            timeoutSeconds: 10,
            requireUTF8: true
        )
        try result.requireSuccess()
        return result.stdout
    }

    static func startTicks(_ pid: Int) throws -> UInt64 {
        let line = try String(contentsOfFile: "/proc/\(pid)/stat", encoding: .utf8)
        guard let end = line.lastIndex(of: ")") else {
            throw AppTerminalError("Malformed task stat")
        }
        let fields = line[line.index(after: end)...].split(whereSeparator: \.isWhitespace)
        guard fields.count > 19, let ticks = UInt64(fields[19]), ticks > 0 else {
            throw AppTerminalError("Missing task start time")
        }
        return ticks
    }

    private static func response(
        _ cli: WendyE2ESession,
        port: Int
    ) async throws -> HTTPAppFixture.Response {
        let deadline = ContinuousClock.now.advanced(by: .seconds(10))
        while true {
            let result = try await cli.run(
                executable: "/usr/bin/env",
                arguments: [
                    "curl", "--silent", "--show-error",
                    "--noproxy", "*", "--max-time", "2", "--write-out", "\n%{http_code}",
                    "http://127.0.0.1:\(port)/ready",
                ],
                timeoutSeconds: 4,
                requireUTF8: true
            )
            if result.status.exitCode == 7, ContinuousClock.now < deadline {
                try await Task.sleep(for: .milliseconds(200))
                continue
            }
            try result.requireSuccess()
            guard result.stdout.hasSuffix("\n200") else {
                throw AppTerminalError("Expected HTTP 200 on port \(port)")
            }
            return try JSONDecoder().decode(
                HTTPAppFixture.Response.self,
                from: Data(result.stdout.dropLast(4).utf8)
            )
        }
    }

    private static func process(
        _ cli: WendyE2ESession,
        app: HTTPAppFixture,
        port: Int,
        pid: Int,
        version: String
    ) async throws -> Process {
        let birth = try startTicks(pid)
        let response = try await response(cli, port: port)
        let listeners = try await output(cli, ["ss", "-Hltnp", "sport = :\(port)"]).split(
            separator: "\n"
        )
        guard listeners.count == 1, listeners[0].contains("pid=\(pid),"), response.app == app.app,
            response.version == version,
            let uuid = UUID(uuidString: response.instance),
            uuid.uuidString != "00000000-0000-0000-0000-000000000000",
            response.requests > 0
        else { throw AppTerminalError("Incorrect HTTP instance or listener on port \(port)") }
        return Process(pid: pid, birth: birth, instance: uuid, version: response.version)
    }

    private static func sentinel(
        _ cli: WendyE2ESession,
        peer: HTTPAppFixture
    ) async throws -> Process {
        let table = try await output(cli, ctr + ["tasks", "list"])
        let before = try tasks(table, app: peer.app, roles: ["web"])
        let pid = before["web"]!
        let result = try await process(cli, app: peer, port: peer.port, pid: pid, version: "1.0.0")
        let current = try await output(cli, ctr + ["tasks", "list"])
        guard try tasks(current, app: peer.app, roles: ["web"]) == before,
            try startTicks(pid) == result.birth
        else { throw AppTerminalError("Peer changed during observation") }
        return result
    }

    private static func observe(
        _ cli: WendyE2ESession,
        app: HTTPAppFixture,
        ports: [String: Int],
        project: URL,
        expected: [String: String]
    ) async throws -> [String: Service] {
        let before = try tasks(
            try await output(cli, ctr + ["tasks", "list"]),
            app: app.app,
            roles: Set(defaults.keys)
        )
        let rows = try await output(cli, ctr + ["images", "ls"])
        var result: [String: Service] = [:]
        for (role, pid) in before {
            let raw = try await output(cli, ctr + ["containers", "info", app.app + "_" + role])
            let info = try JSONDecoder().decode(Info.self, from: Data(raw.utf8))
            let digest = try image(info: info, rows: rows, app: app.app, role: role)
            let serving = try await process(
                cli,
                app: app,
                port: ports[role]!,
                pid: pid,
                version: role + ":" + expected[role]!
            )
            let root = URL(fileURLWithPath: "/proc/\(pid)/root/app")
            let payload = role + ".py"
            guard
                try Data(contentsOf: root.appendingPathComponent(payload))
                    == Data(contentsOf: project.appendingPathComponent(role + "/" + payload))
            else { throw AppTerminalError("Wrong task payload for " + role) }
            result[role] = try Service(
                process: serving,
                image: digest,
                release: Data(contentsOf: root.appendingPathComponent("release"))
            )
        }
        guard
            try tasks(
                try await output(cli, ctr + ["tasks", "list"]),
                app: app.app,
                roles: Set(defaults.keys)
            ) == before,
            try result.values.allSatisfy({ try startTicks($0.process.pid) == $0.process.birth })
        else { throw AppTerminalError("Compose tasks changed during observation") }
        try verify(result, expected: expected)
        return result
    }

    static func arguments(app: HTTPAppFixture, directory: URL, overrideRelease: Bool) -> [String] {
        let base = [
            "wendy", "--json", "--device", app.device, "run", "--builder", "docker", "--detach",
            "--no-restart", "--skip-cloud-registration", "--prefix", directory.path,
        ]
        return overrideRelease
            ? base + ["--build-arg", "RELEASE=discard", "--build-arg", "RELEASE=" + override] : base
    }

    enum Input: Equatable {
        case directory(mode: Int)
        case file(mode: Int, bytes: Data)
    }

    static func inputs(_ project: URL) throws -> [String: Input] {
        let snapshot = try AuthoringDirectory.observe(project)
        guard let files = snapshot["files"] as? [String: [String: Any]] else {
            throw AppTerminalError("Missing Compose input tree")
        }
        return try files.mapValues { attrs in
            guard let mode = attrs["mode"] as? Int else {
                throw AppTerminalError("Missing Compose input mode")
            }
            if attrs["type"] as? String == "directory" { return .directory(mode: mode) }
            guard attrs["type"] as? String == "file", let data = attrs["contents"] as? Data else {
                throw AppTerminalError("Unexpected Compose project input")
            }
            return .file(mode: mode, bytes: data)
        }
    }

    static func requireUnchanged(
        baseline: [String: Input],
        current: [String: Input],
        peer: Process,
        currentPeer: Process
    ) throws {
        guard baseline == current, peer == currentPeer else {
            throw AppTerminalError(
                "Compose build changed project inputs or the unrelated HTTP process"
            )
        }
    }

    static func run(
        _ cli: WendyE2ESession,
        app: HTTPAppFixture,
        peer: HTTPAppFixture,
        secondPort: Int,
        directory: URL
    ) async throws {
        let ports = ["greeter": app.port, "reporter": secondPort]
        try prepare(at: directory, app: app.app, ports: ports)
        let baseline = try inputs(directory)
        let healthy = try await sentinel(cli, peer: peer)
        guard let home = cli.env["HOME"] else { throw AppTerminalError("Missing scenario HOME") }
        var first: [String: Service]?
        for overridden in [false, true] {
            let expected = overridden ? defaults.mapValues { _ in override } : defaults
            let env = [
                "DOCKER_HOST=unix:///run/docker.sock", "WENDY_BUILDX_BUILDER=" + app.app,
                "XDG_CACHE_HOME=" + home + "/cache-" + app.app, "WENDY_RUN_NO_CLOUD_FALLBACK=1",
            ]
            let run = try await cli.run(
                executable: "/usr/bin/env",
                arguments: env
                    + arguments(app: app, directory: directory, overrideRelease: overridden),
                timeoutSeconds: 180,
                requireUTF8: true
            )
            try run.requireSuccess()
            let actual = try await observe(
                cli,
                app: app,
                ports: ports,
                project: directory,
                expected: expected
            )
            let peerNow = try await sentinel(cli, peer: peer)
            try requireUnchanged(
                baseline: baseline,
                current: inputs(directory),
                peer: healthy,
                currentPeer: peerNow
            )
            let encoder = JSONEncoder()
            encoder.outputFormatting = .sortedKeys
            print(
                "Compose service observations "
                    + String(decoding: try encoder.encode(actual), as: UTF8.self)
            )
            print(
                "Unrelated HTTP process "
                    + String(decoding: try encoder.encode(peerNow), as: UTF8.self)
            )
            if let first { try verifyRebuilt(actual, after: first) }
            first = actual
        }
    }
}
