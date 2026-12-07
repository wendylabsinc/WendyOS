import Foundation
import Testing
import WendyE2ETesting

/// Local Apps transport controls, not authentication or Cloud acceptance.
@Suite(.serialized, .enabled(if: WendyE2EMachine.cli.isLocal && WendyE2EMachine.cli.os != .windows))
struct AppsAuthStatusFixtureTests {
    /** The actual CLI reads its fresh session config with no account or network. */
    @Test
    func `reads the real logged out status through native argv`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            let before = try await Self.shellStatus(cli)
            let result = try await AppsAuthStatusFixture.read(cli)
            try Self.samePrivateResult(result, before)
            let decoded = try JSONDecoder().decode(Status.self, from: Data(result.stdout.utf8))
            #expect(!decoded.loggedIn && decoded.sessions.isEmpty)
            #expect(!result.timedOut)
        }
    }

    /** Inert public metadata proves literal per-command config selection, not login. */
    @Test
    func `keeps literal native config overrides and private output`() async throws {
        let recorder = try WendyE2ERecorder(filePath: #filePath, function: #function, line: #line)
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            _ = try await cli.run(executable: "/bin/pwd", arguments: [], timeoutSeconds: 5)
            let firstMarker = "apps-status-private-" + UUID().uuidString
            let secondMarker = "apps-status-control-" + UUID().uuidString
            let first = try Self.config(
                cli,
                directory: "status one ' $literal",
                marker: firstMarker
            )
            let second = try Self.config(cli, directory: "status two", marker: secondMarker)
            let overrides = [
                "WENDY_CONFIG_DIR": first.path,
                "WENDY_E2E_APPS_ACCOUNT": "public account ' $literal",
            ]
            let before = try await Self.shellStatus(cli, overrides: overrides)
            let result = try await AppsAuthStatusFixture.read(cli, environmentOverrides: overrides)
            try Self.samePrivateResult(result, before)
            let status = try JSONDecoder().decode(Status.self, from: Data(result.stdout.utf8))
            guard status.sessions.map(\.context) == [firstMarker] else {
                throw ControlFailure.status
            }
            let control = try await AppsAuthStatusFixture.read(
                cli,
                environmentOverrides: ["WENDY_CONFIG_DIR": second.path]
            )
            let controlStatus = try JSONDecoder().decode(
                Status.self,
                from: Data(control.stdout.utf8)
            )
            guard controlStatus.sessions.map(\.context) == [secondMarker] else {
                throw ControlFailure.status
            }
            let restored = try await AppsAuthStatusFixture.read(cli)
            let restoredStatus = try JSONDecoder().decode(
                Status.self,
                from: Data(restored.stdout.utf8)
            )
            #expect(!restoredStatus.loggedIn && restoredStatus.sessions.isEmpty)
            try Self.unchanged(cli, first)
            try Self.unchanged(cli, second)
            let recording = try String(contentsOfFile: recorder.recordPath, encoding: .utf8)
            // Marker is only in owned file content/stdout, never in an env value.
            guard !recording.contains(firstMarker), !recording.contains(secondMarker),
                recording.contains("<private>")
            else { throw ControlFailure.privacy }
        }
    }

    /** A real CLI alias reachable only through deferred HOME expansion must survive per-command config overrides. */
    @Test
    func `preserves deferred session PATH while selecting inert config metadata`() async throws {
        let recorder = try WendyE2ERecorder(filePath: #filePath, function: #function, line: #line)
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            let found = try await cli.run(
                executable: "/usr/bin/which",
                arguments: ["wendy"],
                timeoutSeconds: 5,
                recording: .privateCommand
            )
            try found.requireSuccess()
            let executable = found.stdout.trimmingCharacters(in: .whitespacesAndNewlines)
            guard executable.hasPrefix("/"),
                FileManager.default.isExecutableFile(atPath: executable),
                let home = cli.env["HOME"]
            else { throw ControlFailure.status }
            try AppsFixtureFiles.withDirectory(cli, path: home) { files in
                try files.makeDirectory("auth-status-bin")
                try files.requireSymbolicLink("auth-status-bin/wendy", to: executable)
            }
            let marker = "apps-status-inherited-private-" + UUID().uuidString
            let config = try Self.config(cli, directory: "inherited status config", marker: marker)
            var environment = cli.env
            environment["PATH"] = "$HOME/auth-status-bin:/usr/bin:/bin"
            let inherited = try await WendyE2ESession.begin(
                for: cli.machine,
                workingDirectory: cli.workingDirectory,
                env: environment,
                resetDirectoriesOnFirstCommand: false,
                recorder: recorder
            )
            var primary: (any Error)?
            do {
                let overrides = ["WENDY_CONFIG_DIR": config.path]
                let before = try await Self.shellStatus(inherited, overrides: overrides)
                guard before.status.isSuccess else { throw ControlFailure.status }
                let actual = try await AppsAuthStatusFixture.request(
                    inherited,
                    environmentOverrides: overrides
                )
                try Self.samePrivateResult(actual, before)
                let status = try JSONDecoder().decode(Status.self, from: Data(actual.stdout.utf8))
                guard status.sessions.map(\.context) == [marker] else {
                    throw ControlFailure.status
                }
                for key in ["", "-x", "bad=key", "line\nnext", "Ä"] {
                    do {
                        _ = try await AppsAuthStatusFixture.request(
                            inherited,
                            environmentOverrides: [key: "ignored"]
                        )
                        throw ControlFailure.status
                    } catch WendyOwnedProcessError.invalidArguments {}
                }
                try Self.unchanged(cli, config)
                let recording = try String(contentsOfFile: recorder.recordPath, encoding: .utf8)
                guard !recording.contains(marker), recording.contains("<private>") else {
                    throw ControlFailure.privacy
                }
            } catch { primary = error }
            do { try await inherited.end() } catch { primary = primary ?? error }
            if let primary { throw primary }
        }
    }

    /** Real file errors retain exit/streams, while callers receive sanitized failures. */
    @Test
    func `preserves a real CLI failure without recording its stderr`() async throws {
        let recorder = try WendyE2ERecorder(filePath: #filePath, function: #function, line: #line)
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            _ = try await cli.run(executable: "/bin/pwd", arguments: [], timeoutSeconds: 5)
            let marker = "apps-status-private-error-" + UUID().uuidString
            let path = try AppsFixtureFiles.withRoot(cli) { files in
                try files.write(Data("owned non-directory control".utf8), to: marker)
                guard let work = cli.workingDirectory else { throw ControlFailure.status }
                return work + "/" + marker
            }
            let overrides = ["WENDY_CONFIG_DIR": path]
            let before = try await Self.shellStatus(cli, overrides: overrides)
            let result = try await AppsAuthStatusFixture.request(
                cli,
                environmentOverrides: overrides
            )
            try Self.samePrivateResult(result, before)
            struct ErrorEnvelope: Decodable {
                struct Detail: Decodable {
                    let code: String
                    let exit: Int
                    let message: String
                }
                let error: Detail
            }
            let error = try JSONDecoder().decode(ErrorEnvelope.self, from: Data(result.stderr.utf8))
            guard result.status.exitCode == 1, !result.timedOut, result.stdout.isEmpty,
                error.error.code == "error", error.error.exit == 1,
                error.error.message.contains(marker),
                error.error.message.hasPrefix("creating configured device state directory:")
            else { throw ControlFailure.status }
            var refused = false
            do {
                _ = try await AppsAuthStatusFixture.read(cli, environmentOverrides: overrides)
            } catch let failure as AppsDeploymentFixture.Prerequisite {
                guard failure.description == "Private command failed (\(result.status))",
                    !failure.description.contains(marker)
                else { throw ControlFailure.privacy }
                refused = true
            }
            #expect(refused)
            let recording = try String(contentsOfFile: recorder.recordPath, encoding: .utf8)
            guard !recording.contains(marker), recording.contains("<private>") else {
                throw ControlFailure.privacy
            }
        }
    }

    /** A real CLI blocked in config ReadFile is bounded; the session remains usable. */
    @Test
    func `bounds a real config FIFO and keeps the session usable`() async throws {
        let recorder = try WendyE2ERecorder(filePath: #filePath, function: #function, line: #line)
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            _ = try await cli.run(executable: "/bin/pwd", arguments: [], timeoutSeconds: 5)
            let directory = try AppsFixtureFiles.withRoot(cli) { files in
                try files.makeDirectory("status-fifo")
                guard let work = cli.workingDirectory else { throw ControlFailure.status }
                return work + "/status-fifo"
            }
            let fifo = directory + "/config.json"
            try (await cli.run(executable: "/usr/bin/mkfifo", arguments: [fifo], timeoutSeconds: 5))
                .requireSuccess()
            defer { try? FileManager.default.removeItem(atPath: fifo) }
            // SIGKILL cannot flush Go counters. Keep both real terminated CLI
            // receipts outside the measured interval, never erase or synthesize
            // counters, and retain the ordinary measured follow-up below.
            let timeoutRoot = recorder.goCoverageDirectoryPath.map {
                URL(fileURLWithPath: $0).deletingLastPathComponent()
                    .appendingPathComponent("expected-timeouts", isDirectory: true)
            }
            let shellStart = Date()
            let before = try await Self.shellStatus(
                cli,
                overrides: Self.timeoutOverrides(
                    timeoutRoot,
                    name: "shell",
                    configDirectory: directory
                ),
                timeoutSeconds: 1
            )
            let shellEnd = Date()
            let start = ContinuousClock.now
            let nativeStart = Date()
            let result = try await AppsAuthStatusFixture.request(
                cli,
                environmentOverrides: Self.timeoutOverrides(
                    timeoutRoot,
                    name: "native",
                    configDirectory: directory
                ),
                timeoutSeconds: 1
            )
            let nativeEnd = Date()
            let elapsed = start.duration(to: .now)
            try Self.samePrivateResult(result, before)
            #expect(result.timedOut && result.status.exitCode == 124)
            #expect(elapsed >= .milliseconds(800) && elapsed < .seconds(10))
            #expect(
                result.stdout.isEmpty && result.stderr == "E2E command timed out after 1 seconds\n"
            )
            var evidence: [[String: Any]] = []
            for (name, output, began, ended) in [
                ("shell", before, shellStart, shellEnd),
                ("native", result, nativeStart, nativeEnd),
            ] {
                if let receipt = try await Self.timeoutEvidence(
                    cli,
                    root: timeoutRoot,
                    name: name,
                    output: output,
                    began: began,
                    ended: ended
                ) {
                    evidence.append(receipt)
                }
            }
            try FileManager.default.removeItem(atPath: fifo)
            #expect(!FileManager.default.fileExists(atPath: fifo))
            let next = try await AppsAuthStatusFixture.read(cli)
            let status = try JSONDecoder().decode(Status.self, from: Data(next.stdout.utf8))
            #expect(!status.loggedIn && status.sessions.isEmpty)
            if let timeoutRoot, let measured = recorder.goCoverageDirectoryPath {
                let measuredCount = try WendyE2ECoverage.checkCLICounters(
                    URL(fileURLWithPath: measured)
                )
                try #require(evidence.count == 2 && measuredCount == 1)
                let manifest: [String: Any] = [
                    "executedCLIInvocations": evidence.count + measuredCount,
                    "terminatedUnmeasuredCLIInvocations": evidence.count,
                    "measuredCLIInvocations": measuredCount, "timeouts": evidence,
                    "fifoRemoved": true,
                    "sessionReusable": true,
                ]
                try JSONSerialization.data(
                    withJSONObject: manifest,
                    options: [.sortedKeys, .prettyPrinted]
                )
                .write(to: timeoutRoot.appendingPathComponent("summary.json"), options: .atomic)
            }
        }
    }

    private static func timeoutOverrides(
        _ root: URL?,
        name: String,
        configDirectory: String
    ) throws -> [String: String] {
        var values = ["WENDY_CONFIG_DIR": configDirectory]
        if let root {
            let path = root.appendingPathComponent(name, isDirectory: true)
            try FileManager.default.createDirectory(
                at: path,
                withIntermediateDirectories: true,
                attributes: [.posixPermissions: 0o700]
            )
            guard try FileManager.default.contentsOfDirectory(atPath: path.path).isEmpty else {
                throw ControlFailure.status
            }
            values["GOCOVERDIR"] = path.path
        }
        return values
    }

    private static func timeoutEvidence(
        _ cli: WendyE2ESession,
        root: URL?,
        name: String,
        output: WendyE2EShellResult,
        began: Date,
        ended: Date
    ) async throws -> [String: Any]? {
        guard output.timedOut, output.status.exitCode == 124, let leader = output.processID else {
            throw ControlFailure.status
        }
        var receipt: (name: String, pid: String)?
        if let root {
            receipt = try onlyCLIStart(
                root.appendingPathComponent(name),
                began: began,
                ended: ended
            )
        }
        for pid in Set([leader, receipt?.pid].compactMap { $0 }) {
            let absent = try await cli.run(
                executable: "/bin/kill",
                arguments: ["-0", pid],
                timeoutSeconds: 5
            )
            try #require(absent.status.isFailure)
        }
        guard let receipt else { return nil }
        return [
            "directory": name, "startReceipt": receipt.name,
            "cliPID": receipt.pid, "supervisorPID": leader,
            "exitCode": 124, "timedOut": true, "processAbsent": true,
            "status": "terminated-unmeasured",
        ]
    }

    /// One actual start, inside this command's wall-clock bounds, with no flush.
    /// Lost/extra starts or an unexpectedly completed invocation remain failures.
    private static func onlyCLIStart(
        _ directory: URL,
        began: Date,
        ended: Date
    ) throws -> (name: String, pid: String) {
        let files = try FileManager.default.contentsOfDirectory(atPath: directory.path)
        let starts = files.filter { $0.hasPrefix("invocation.") }
        guard starts.count == 1, !files.contains(where: { $0.hasPrefix("covcounters.") }) else {
            throw ControlFailure.status
        }
        let name = starts[0]
        let fields = name.split(separator: ".")
        guard fields.count == 3, let pid = Int32(fields[1]), pid > 0,
            let timestamp = Int64(fields[2]), timestamp > 0
        else { throw ControlFailure.status }
        let instant = Double(timestamp) / 1_000_000_000
        guard instant >= began.timeIntervalSince1970, instant <= ended.timeIntervalSince1970 else {
            throw ControlFailure.status
        }
        let receipt = directory.appendingPathComponent(name)
        let attributes = try FileManager.default.attributesOfItem(atPath: receipt.path)
        guard attributes[.type] as? FileAttributeType == .typeRegular,
            (attributes[.size] as? NSNumber)?.int64Value == 0
        else { throw ControlFailure.status }
        return (name, String(pid))
    }

    private static func shellStatus(
        _ cli: WendyE2ESession,
        overrides: [String: String] = [:],
        timeoutSeconds: Int = 180
    ) async throws -> WendyE2EShellResult {
        let prefix = overrides.sorted { $0.key < $1.key }.map {
            $0.key + "=" + AppsDeploymentFixture.quote($0.value)
        }.joined(separator: " ")
        return try await AppsDeploymentFixture.command(
            cli,
            (prefix.isEmpty ? "" : "env " + prefix + " ") + "wendy --json auth status",
            timeoutSeconds: timeoutSeconds,
            recording: .privateCommand
        )
    }
    private static func samePrivateResult(
        _ actual: WendyE2EShellResult,
        _ old: WendyE2EShellResult
    ) throws {
        guard actual.status.exitCode == old.status.exitCode, actual.timedOut == old.timedOut,
            actual.stdout == old.stdout, actual.stderr == old.stderr
        else { throw ControlFailure.status }
    }
    private struct Config {
        let directory: String
        let path: String
        let bytes: Data
    }
    private static func config(
        _ cli: WendyE2ESession,
        directory: String,
        marker: String
    ) throws -> Config {
        // Metadata only: no API key, certificate, private key or valid endpoint.
        let bytes = try JSONSerialization.data(withJSONObject: [
            "currentContext": marker,
            "auth": [["name": marker, "cloudGRPC": "unused.example.invalid:443"]],
        ])
        return try AppsFixtureFiles.withRoot(cli) { files in
            try files.makeDirectory(directory)
            try files.write(bytes, to: directory + "/config.json")
            guard let work = cli.workingDirectory else { throw ControlFailure.status }
            return Config(directory: directory, path: work + "/" + directory, bytes: bytes)
        }
    }
    private static func unchanged(_ cli: WendyE2ESession, _ config: Config) throws {
        try AppsFixtureFiles.withRoot(cli) {
            guard try $0.read(config.directory + "/config.json") == config.bytes else {
                throw ControlFailure.status
            }
        }
    }
    private struct Status: Decodable {
        struct Session: Decodable { let context: String }
        let loggedIn: Bool
        let sessions: [Session]
    }
    private enum ControlFailure: Error { case status, privacy }
}
