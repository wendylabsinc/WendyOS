#if os(macOS) || os(Linux)
    import Foundation
    import Testing
    import WendyE2ETesting

    @testable import SwiftE2ETestingCLI

    @Suite
    struct WorkflowAttemptTests {
        private let product = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
            .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
            .deletingLastPathComponent()

        // Run the literal Bash block from the named step, including heredocs and blank lines.
        private func script(
            _ source: String,
            step name: String,
            indent: Int,
            id: String? = nil
        ) throws -> String {
            let pad = String(repeating: " ", count: indent)
            let steps = source.components(separatedBy: "\n" + pad + "- name: ").dropFirst()
            let matches = steps.filter { $0.hasPrefix(name + "\n") }
            try #require(matches.count == 1)
            let step = try #require(matches.first)
            try #require(step.contains("\n" + pad + "  shell: bash\n"))
            if let id {
                try #require(step.contains("\n" + pad + "  id: " + id + "\n"))
            }
            let start = try #require(step.range(of: "\n" + pad + "  run: |\n"))
            let bodyIndent = pad + "    "
            return step[start.upperBound...].components(separatedBy: "\n")
                .prefix { $0.isEmpty || $0.hasPrefix(bodyIndent) }
                .map { String($0.dropFirst(bodyIndent.count)) }.joined(separator: "\n")
        }

        private func action() throws -> String {
            try String(
                contentsOf: product.appendingPathComponent(
                    ".github/actions/swift-e2e-run/action.yml"
                ),
                encoding: .utf8
            )
        }

        @Test(arguments: ["Swift E2E Tests", "Build products and release"], [1, 2, 12])
        func `producer and analysis consumer agree on the retry artifact`(
            caller: String,
            attempt: Int
        ) async throws {
            let root = try CoverageIO.temporaryDirectory()
            defer { try? FileManager.default.removeItem(at: root) }
            let cli = try await WendyE2ESession.begin(for: .current, workingDirectory: root.path)
            let action = try action()
            let workflow = try String(
                contentsOf: product.appendingPathComponent(".github/workflows/swift-e2e-tests.yml"),
                encoding: .utf8
            )
            let input = try #require(action.range(of: "\n  workflow_id:\n"))
            let fields = action[input.upperBound...].components(separatedBy: "\n")
                .prefix { $0.hasPrefix("    ") }
            let field = try #require(fields.first { $0.hasPrefix("    default: ") })
            let env = [
                "HOME": root.path, "PATH": "/usr/bin:/bin", "RUNNER_TEMP": root.path,
                "GITHUB_WORKFLOW": caller, "GITHUB_RUN_ID": "123",
                "GITHUB_RUN_ATTEMPT": String(attempt),
            ]
            let runID = "swift-e2e-tests.gh123"
            let suffix = String(format: "%04d", attempt)
            let producer = try script(
                action,
                step: "Compute Swift E2E run ID (Unix)",
                indent: 4,
                id: "e2e-run-unix"
            )
            let job = try #require(workflow.range(of: "\n  swift-e2e-analyze:\n"))
            let analysis = workflow[job.upperBound...].components(
                separatedBy: "\n  swift-e2e-passed:\n"
            )[0]
            let consumer = try script(
                analysis,
                step: "Compute Swift E2E run ID",
                indent: 6,
                id: "e2e-run"
            )

            for (file, command, expected) in [
                ("producer", producer, ["run_id=\(runID).local-ubuntu-24.\(suffix)"]),
                (
                    "consumer", consumer,
                    [
                        "run_artifact_id=\(runID).run.\(suffix)",
                        "run_dir=\(root.path)/wendy/\(runID)",
                    ]
                ),
            ] {
                let output = root.appendingPathComponent(file)
                var environment = env
                if file == "producer" {
                    environment["WORKFLOW_ID"] = String(field.dropFirst("    default: ".count))
                    environment["TARGET_ID"] = "local-ubuntu-24"
                }
                environment["GITHUB_OUTPUT"] = output.path
                let result = try await cli.run(
                    executable: "/bin/bash",
                    arguments: ["-euo", "pipefail", "-c", command],
                    environment: environment,
                    timeoutSeconds: 10
                )
                try result.requireSuccess()
                let lines = try String(contentsOf: output, encoding: .utf8).split(separator: "\n")
                #expect(lines.map(String.init).sorted() == expected.sorted())
            }
        }

        @Test(arguments: [0, 23])
        func `host setup creates an attempt only on failure and preserves its exit and log`(
            status: Int
        ) async throws {
            let root = try CoverageIO.temporaryDirectory()
            defer { try? FileManager.default.removeItem(at: root) }
            let scripts = root.appendingPathComponent("swift/Scripts")
            try FileManager.default.createDirectory(at: scripts, withIntermediateDirectories: true)
            try "echo setup-stdout\necho setup-stderr >&2\nexit \(status)\n".write(
                to: scripts.appendingPathComponent("E2ESetup.sh"),
                atomically: true,
                encoding: .utf8
            )
            let command = try script(action(), step: "Set up Swift E2E host (Unix)", indent: 4)
            let cli = try await WendyE2ESession.begin(for: .current, workingDirectory: root.path)
            let id = "test-host-setup"
            let result = try await cli.run(
                executable: "/bin/bash",
                arguments: ["-c", command],
                environment: [
                    "HOME": root.path, "PATH": "/usr/bin:/bin", "RUN_ID": id,
                    "RUNNER_TEMP": root.path,
                ],
                timeoutSeconds: 15
            )
            #expect(result.status.exitCode == status)
            #expect(!result.timedOut)
            let originalLog = try String(
                contentsOf: root.appendingPathComponent("wendy-setup/\(id).log"),
                encoding: .utf8
            )
            #expect(originalLog.contains("setup-stdout\nsetup-stderr\n"))
            let run = root.appendingPathComponent("wendy/\(id)")
            if status == 0 {
                #expect(!FileManager.default.fileExists(atPath: run.path))
            } else {
                #expect(
                    try String(
                        contentsOf: run.appendingPathComponent("attempt.log"),
                        encoding: .utf8
                    ) == originalLog
                )
                let receipt = try CoverageIO.read(run.appendingPathComponent("attempt.json"))
                #expect(receipt["kind"] as? String == "wendy-e2e-attempt")
                #expect(receipt["attemptID"] as? String == id)
                #expect(receipt["exitStatus"] as? Int == status)
                #expect((receipt["paths"] as? [String: String])?["attemptDirectory"] == run.path)
            }
        }
    }
#endif
