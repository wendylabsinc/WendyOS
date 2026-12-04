#if os(macOS) || os(Linux)
    import Foundation
    import Testing
    import WendyE2ETesting
    @testable import SwiftE2ETestingCLI

    @Suite(.serialized)
    struct AnalyzeWrapperTests {
        enum Scenario: CaseIterable {
            case failedReview, cleanReview, reportOnly, withRepo, withoutRepo, savedReport
        }

        @Test(arguments: Scenario.allCases)
        func `Bash analyze wrapper`(_ scenario: Scenario) async throws {
            try await exercise(scenario, shell: "bash")
        }

        @Test(
            .enabled(
                if: searchPath.components(separatedBy: ":").contains {
                    FileManager.default.isExecutableFile(atPath: $0 + "/pwsh")
                }
            ),
            arguments: Scenario.allCases
        )
        func `PowerShell analyze wrapper`(_ scenario: Scenario) async throws {
            try await exercise(scenario, shell: "pwsh")
        }

        private static var searchPath: String {
            ProcessInfo.processInfo.environment["PATH"] ?? "/usr/bin:/bin"
        }

        private func exercise(_ scenario: Scenario, shell: String) async throws {
            let files = FileManager.default
            let root = try CoverageIO.temporaryDirectory().resolvingSymlinksInPath()
            defer { try? files.removeItem(at: root) }
            let package = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
                .deletingLastPathComponent().deletingLastPathComponent().resolvingSymlinksInPath()
            let scripts = package.deletingLastPathComponent().appendingPathComponent("Scripts")
            let output = root.appendingPathComponent("output")
            let alias = root.appendingPathComponent("output alias")
            let measured = root.appendingPathComponent("tested source")
            let bin = root.appendingPathComponent("bin")
            let trace = root.appendingPathComponent("calls")
            for dir in [bin, measured, output] {
                try files.createDirectory(at: dir, withIntermediateDirectories: false)
            }
            try files.createSymbolicLink(at: alias, withDestinationURL: output)
            let prefix = "swift-e2e-tests.fixture"
            let runs = ["a", "b"].map { output.appendingPathComponent(prefix + "." + $0) }
            let attempts = runs.map { URL(fileURLWithPath: $0.path + ".local.0001") }
            for attempt in attempts {
                try files.createDirectory(at: attempt, withIntermediateDirectories: false)
                try Data("{}".utf8).write(to: attempt.appendingPathComponent("attempt.json"))
            }
            let saved = output.appendingPathComponent(prefix + ".saved")
            let reports = scenario == .savedReport ? [saved] : runs
            for report in reports {
                try files.createDirectory(at: report, withIntermediateDirectories: false)
                try Data().write(to: report.appendingPathComponent("index.html"))
            }

            // Capture the final argv, cwd and outcome. Prefix a present environment value
            // to distinguish even a literal "unset" from an absent variable.
            let capture = #"""
                #!/bin/sh
                set -eu
                { printf '%s\0' "$(pwd -P)" "${WENDY_E2E_REVIEW_OUTCOME+set:}${WENDY_E2E_REVIEW_OUTCOME-}" "$@"; printf '\n'; } >> "$TRACE"
                if [ "${3-}" = review ] && [ "${5##*/}" = "$FAILING_RUN" ]; then exit 7; fi
                """#
            // A fixed report timestamp keeps lookup independent of BSD/GNU stat.
            for (name, body) in [("swift", capture), ("stat", "#!/bin/sh\nprintf '100\\n'")] {
                let url = bin.appendingPathComponent(name)
                try Data(body.utf8).write(to: url)
                try files.setAttributes([.posixPermissions: 0o700], ofItemAtPath: url.path)
            }

            let forwarding = scenario == .withRepo || scenario == .withoutRepo
            let aggregate = scenario != .reportOnly && scenario != .savedReport
            let useAlias = forwarding || scenario == .savedReport
            var args =
                shell == "bash"
                ? [scripts.appendingPathComponent("E2EAnalyze.sh").path]
                : [
                    "-NoLogo", "-NoProfile", "-NonInteractive", "-File",
                    scripts.appendingPathComponent("E2EAnalyze.ps1").path,
                ]
            args += [
                "--stage", aggregate ? "all" : "report", "--output-dir",
                (useAlias ? alias : output).path,
                "--run-id", scenario == .savedReport ? saved.lastPathComponent : prefix,
                "--no-open",
            ]
            let diff = forwarding ? ["--diff", "base...tested"] : []
            args += diff
            if scenario == .withRepo { args += ["--repo", measured.lastPathComponent] }
            let session = try await WendyE2ESession.begin(
                for: .current,
                workingDirectory: root.path
            )
            let result = try await session.run(
                executable: shell,
                arguments: args,
                environment: [
                    "PATH": bin.path + ":" + Self.searchPath, "HOME": root.path,
                    "TMPDIR": root.path,
                    "DOTNET_CLI_HOME": root.path, "POWERSHELL_TELEMETRY_OPTOUT": "1",
                    "TRACE": trace.path,
                    "FAILING_RUN": scenario == .failedReview || scenario == .reportOnly
                        ? runs[0].lastPathComponent : "",
                ],
                timeoutSeconds: 30
            )
            #expect(
                !result.timedOut && result.status.exitCode == (scenario == .failedReview ? 7 : 0),
                "\(result.stderr)"
            )

            let calls = try String(contentsOf: trace, encoding: .utf8).split(separator: "\n").map {
                // Both wrappers may spell an absolute output path through the supplied symlink.
                $0.components(separatedBy: "\0").map { field in
                    field.hasPrefix("/")
                        ? URL(fileURLWithPath: field).resolvingSymlinksInPath().path : field
                }
            }
            func call(_ stage: String, _ arguments: [String], outcome: String = "") -> [String] {
                [package.path, outcome, "run", "swift-e2e-testing", stage] + arguments + [""]
            }
            let repo = scenario == .withRepo ? ["--repo", measured.path] : []
            var expected: [[String]] = []
            if aggregate {
                expected.append(
                    call(
                        "aggregate",
                        ["--output-dir", output.path, "--package-dir", package.path] + repo + diff
                            + attempts.map(\.path)
                    )
                )
                for run in runs {
                    expected.append(call("review", ["--run-dir", run.path] + diff + repo))
                }
            }
            for run in reports {
                expected.append(
                    call(
                        "report",
                        ["--run-dir", run.path] + repo,
                        outcome: scenario == .failedReview && run == runs[0] ? "set:failure" : ""
                    )
                )
            }
            #expect(calls == expected)
        }
    }
#endif
