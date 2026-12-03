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

    static let script = URL(fileURLWithPath: #filePath)
        .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        .deletingLastPathComponent().deletingLastPathComponent()
        .appendingPathComponent(".github/ci-tests/project-authoring/pty_driver.py").path

    static func scenario(kind: String) -> CLIAndAgentScenario {
        CLIAndAgentScenario(
            before: { cli, _ in
                try #require(supported, "\(prerequisite)")
                if kind == "init" { try await FirstAppFixture.requirePythonScaffoldTools(cli) }
                try await cli.sh("python3 -I \(LocalCLIAssertions.quote(script)) prepare \(kind)")
            },
            after: { cli, _ in
                try await cli.sh("python3 -I \(LocalCLIAssertions.quote(script)) cleanup")
            }
        )
    }

    static func state(_ cli: WendyE2ESession) async throws -> (root: String, appID: String) {
        let state = try FirstAppFixture.object(
            try await LocalCLIAssertions.read(cli, path: "authoring-state.json")
        )
        return (try #require(state["root"] as? String), try #require(state["appId"] as? String))
    }

    static func terminal(
        _ cli: WendyE2ESession,
        root: String,
        name: String,
        workingDirectory: String? = nil,
        launcher: [String] = [],
        arguments: [String],
        steps: [Step]
    ) async throws -> String {
        let plan: [String: Any] = [
            "argv": launcher + ["wendy"] + arguments, "cwd": workingDirectory ?? root + "/project",
            "receipt": root + "/\(name).process.json",
            "steps": steps.map { step -> [String: Any] in
                var value: [String: Any] = ["expect": step.expected]
                if let input = step.input { value["send"] = input }
                return value
            },
        ]
        let planPath = root + "/\(name).plan.json"
        let text = String(decoding: try JSONSerialization.data(withJSONObject: plan), as: UTF8.self)
        try await LocalCLIAssertions.write(cli, path: planPath, text: text)
        let result = try await cli.sh(
            "cat \(LocalCLIAssertions.quote(planPath)); python3 -I \(LocalCLIAssertions.quote(script)) drive \(LocalCLIAssertions.quote(planPath))"
        ) { $0 }
        let receipt = try FirstAppFixture.object(
            try await LocalCLIAssertions.read(cli, path: root + "/\(name).process.json")
        )
        #expect(receipt["reaped"] as? Bool == true)
        #expect(receipt["groupGone"] as? Bool == true)
        #expect(receipt["timedOut"] as? Bool == false)
        #expect(receipt["exit"] as? Int == 0)
        #expect(receipt["steps"] as? Int == steps.filter { $0.input != nil }.count)
        try #require(
            result.status.isSuccess,
            "PTY driver failed; inspect the recorded terminal output and receipt"
        )
        return result.stdout
    }

    static func observe(_ cli: WendyE2ESession, root: String) async throws -> [String: Any] {
        let result = try await cli.sh(
            "python3 -I \(LocalCLIAssertions.quote(script)) observe \(LocalCLIAssertions.quote(root + "/project"))"
        ) { $0 }
        try result.requireSuccess()
        return try FirstAppFixture.object(result.stdout)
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
        let show = try await FirstAppFixture.run(
            cli,
            ["project", "show", "--file", path, "--json"]
        )
        let summary = try FirstAppFixture.object(show.stdout)
        #expect(summary["manifest"] as? NSDictionary == expected as NSDictionary)
        try await FirstAppFixture.validate(cli, path: path)
    }
}
