import Foundation
import Testing
import WendyE2ETesting

/// Input support for one local user journey; all CLI execution stays in a scenario.
enum ProjectAuthoringFixture {
    static var supported: Bool {
        WendyE2EMachine.cli.isLocal && WendyE2EMachine.cli.os != .windows
            && WendyE2EEnvironment.isolation == .perTest
    }

    static let prerequisite: Comment = "Requires a local POSIX CLI and --isolation per-test"

    struct Step: Sendable {
        let expected: [String]
        let input: String?

        init(_ expected: String, send: String? = nil, also: [String] = []) {
            self.expected = [expected] + also
            self.input = send
        }
    }

    static func scenario(kind: String, directory: AuthoringDirectory) -> CLIAndAgentScenario {
        return CLIAndAgentScenario(
            before: { cli, _ in
                try #require(supported, "\(prerequisite)")
                if kind == "init" { try await FirstAppFixture.requirePythonScaffoldTools(cli) }
                try await cli.sh(":")  // Materialize the scenario sandbox before opening it locally.
                try await directory.prepare(cli, kind: kind)
            },
            after: { _, _ in try await directory.remove() }
        )
    }

    static func terminal(
        _ cli: WendyE2ESession,
        root: String,
        name: String,
        configDirectory: URL? = nil,
        workingDirectory: String? = nil,
        launcher: [String] = [],
        arguments: [String],
        steps: [Step]
    ) async throws -> String {
        #if os(macOS) || os(Linux)
            let config =
                configDirectory
                ?? URL(fileURLWithPath: root).appendingPathComponent(
                    "config-" + UUID().uuidString
                )
            if configDirectory == nil { try AuthoringDirectory.createConfig(config) }
            defer {
                if configDirectory == nil {
                    do { try FileManager.default.removeItem(at: config) } catch {
                        Issue.record(error)
                    }
                }
            }
            let argv = [
                "-u", "CI", "NO_COLOR=1", "COLORFGBG=15;0", "WENDY_ANALYTICS=false",
                "WENDY_NO_UPDATE_CHECK=1", "WENDY_CONFIG_DIR=" + config.path, "/bin/sh",
                "-c", #"cd "$1" && shift && exec "$@""#, name,
                workingDirectory ?? root + "/project",
            ]
            return try await cli.withProcess(
                executable: "/usr/bin/env",
                arguments: argv + launcher + ["wendy"] + arguments,
                mode: .pty(rows: 44, columns: 140),
                timeoutSeconds: 40
            ) { process in
                var screen = try WendyE2ETerminalScreen(rows: 44, columns: 140)
                for step in steps {
                    let end = ContinuousClock.now.advanced(by: .seconds(8))
                    var fresh = [UInt8]()
                    while true {
                        guard let chunk = try await process.readStdout(deadline: end) else {
                            throw AppTerminalError(
                                "CLI exited before " + step.expected.joined(separator: ", ")
                            )
                        }
                        fresh += chunk
                        for reply in try screen.feed(chunk) {
                            try await process.write(reply, deadline: end)
                        }
                        let visible = String(decoding: fresh, as: UTF8.self).replacingOccurrences(
                            of: #"\x1b(?:\[[0-?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\))"#,
                            with: "",
                            options: .regularExpression
                        )
                        if step.expected.allSatisfy({ visible.contains($0) }) { break }
                    }
                    if let input = step.input {
                        try await process.write(Array(input.utf8), deadline: end)
                    }
                }
                let exit = try await process.wait(deadline: .now.advanced(by: .seconds(40)))
                guard exit.isSuccess else {
                    throw AppTerminalError("Interactive CLI exited \(exit)")
                }
                return String(decoding: try await process.stdoutSnapshot(), as: UTF8.self)
            }
        #else
            throw AppTerminalError("Interactive authoring requires a POSIX session")
        #endif
    }

    static func observe(_ cli: WendyE2ESession, root: String) async throws -> [String: Any] {
        try AuthoringDirectory.observe(URL(fileURLWithPath: root + "/project"))
    }

    static func storageSteps(namespace: String, ending: String) -> [Step] {
        var steps: [Step] = [
            .init("Edit project (app defaults)", send: "Choose app or service scope\r"),
            .init("Choose a scope", send: "api\r"),
            .init("Edit service api", send: "Add a capability\r"),
            .init("Choose what to add", send: "persist\r"),
            .init("Storage namespace", send: "\r"),
            .init("Storage namespace is required", send: namespace + "\r"),
            .init("Mount path", send: "\u{1}\u{B}/data/authoring\r"),
        ]
        steps.append(
            .init(
                "Edit service api",
                send: ending == "discard" ? "Discard changes and exit\r" : "Review and save\r",
                also: ["Persistent storage: \(namespace)", "/data/authoring"]
            )
        )
        if ending != "discard" {
            steps.append(
                .init(
                    "Save these changes?",
                    send: ending == "save" ? "y" : "n",
                    also: ["/services/api/entitlements", namespace, "/data/authoring", "persist"]
                )
            )
        }
        return steps
    }

    static func inspectInFreshProcesses(
        _ cli: WendyE2ESession,
        root: String,
        expected: [String: Any]
    ) async throws {
        let path = root + "/project/wendy.json"
        let config = AuthoringDirectory.config(in: root)
        let show = try await FirstAppFixture.run(
            cli,
            ["project", "show", "--file", path, "--json"],
            configDirectory: config
        )
        let summary = try FirstAppFixture.object(show.stdout)
        #expect(summary["manifest"] as? NSDictionary == expected as NSDictionary)
        try await FirstAppFixture.validate(cli, path: path, configDirectory: config)
    }
}
