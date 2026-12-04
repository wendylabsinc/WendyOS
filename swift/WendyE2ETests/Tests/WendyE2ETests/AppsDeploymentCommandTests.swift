import Foundation
import Testing
import WendyE2ETesting

/// Local transport controls, not additional Cloud operator acceptance cases.
@Suite(
    .serialized,
    .enabled(if: WendyE2EMachine.cli.isLocal && WendyE2EMachine.cli.os != .windows)
)
struct AppsDeploymentCommandTests {
    /** The shared command path retains the session's cwd, isolated HOME and config. */
    @Test
    func `keeps the session working directory and environment`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            let command =
                "printf '%s\\n' \"$PWD\" \"$HOME\" \"$WENDY_CONFIG_DIR\"; printf 'separate stderr\\n' >&2"
            let expected = try await cli.sh(command) { result in
                try result.requireSuccess()
                return result
            }
            let result = try await AppsDeploymentFixture.command(cli, command)
            try #require(result.status.isSuccess)
            // Compare the expanded local session paths, not host-global defaults.
            // Gate the CLI invocation below on the actual isolated environment.
            try #require(result.stdout == expected.stdout)
            #expect(result.stderr == "separate stderr\n")

            // Exercise the real CLI with no saved account, including the upper
            // accepted deadline without waiting for it to elapse.
            let status = try await AppsDeploymentFixture.command(
                cli,
                "wendy --json auth status",
                timeoutSeconds: 600
            )
            try #require(status.status.isSuccess)
            #expect(status.stderr.isEmpty)
            struct Status: Decodable { let loggedIn: Bool }
            let decoded = try JSONDecoder().decode(Status.self, from: Data(status.stdout.utf8))
            #expect(!decoded.loggedIn)
        }
    }

    /** An ordinary failed command keeps its exact exit code and both output streams. */
    @Test
    func `preserves a nonzero command exit and separate output streams`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            let result = try await AppsDeploymentFixture.command(
                cli,
                "printf 'partial stdout\\n'; printf 'partial stderr\\n' >&2; exit 23",
                timeoutSeconds: 5
            )
            #expect(result.status.exitCode == 23)
            #expect(!result.timedOut)
            #expect(result.stdout == "partial stdout\n")
            #expect(result.stderr == "partial stderr\n")
        }
    }

    /** A command's own exit 124 must not be relabeled as an elapsed deadline. */
    @Test
    func `does not add a timeout diagnostic to a command that exits 124`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            let result = try await AppsDeploymentFixture.command(
                cli,
                "printf 'command chose 124\\n' >&2; exit 124",
                timeoutSeconds: 5
            )
            #expect(result.status.exitCode == 124)
            #expect(result.stdout.isEmpty)
            #expect(!result.timedOut)
            #expect(result.stderr == "command chose 124\n")
        }
    }

    /** A real FIFO read is bounded and retains output written before it blocked. */
    @Test
    func `bounds a FIFO read and retains partial output`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            try await cli.sh("mkfifo blocked.fifo")
            let begin = ContinuousClock.now
            let result = try await AppsDeploymentFixture.command(
                cli,
                "printf 'before read\\n'; printf 'before error\\n' >&2; cat blocked.fifo",
                timeoutSeconds: 1
            )
            let elapsed = begin.duration(to: .now)
            #expect(result.status.exitCode == 124)
            #expect(result.timedOut)
            #expect(result.stdout == "before read\n")
            #expect(result.stderr == "before error\nE2E command timed out after 1 seconds\n")
            #expect(elapsed >= .milliseconds(800) && elapsed < .seconds(10))
            try await cli.sh("rm blocked.fifo && test ! -e blocked.fifo")
            let next = try await AppsDeploymentFixture.command(cli, "printf 'still usable\\n'")
            #expect(next.status.isSuccess)
            #expect(next.stdout == "still usable\n")
        }
    }

    /** Deadline cleanup reaches children and grandchildren but leaves another command alive. */
    @Test
    func `removes timed out descendants without killing an unrelated process`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            // Hold a separate native process scope open throughout the timed
            // command. Shell background-list precedence must not decide its cwd.
            let unrelatedPID = try await cli.withProcess(
                executable: "/bin/sleep",
                arguments: ["30"],
                timeoutSeconds: 30,
                transcriptLimit: 1024
            ) { unrelated in
                try await unrelated.closeStdin()
                let pid = await unrelated.pid
                let before = try await cli.run(
                    executable: "/bin/kill",
                    arguments: ["-0", String(pid)],
                    timeoutSeconds: 5
                )
                try before.requireSuccess()
                let result = try await AppsDeploymentFixture.command(
                    cli,
                    #"/bin/sh -c 'sleep 30 & echo $! > grandchild.pid; wait' & echo $! > child.pid; wait"#,
                    timeoutSeconds: 1
                )
                try #require(result.status.exitCode == 124 && result.timedOut)
                let after = try await cli.run(
                    executable: "/bin/kill",
                    arguments: ["-0", String(pid)],
                    timeoutSeconds: 5
                )
                try after.requireSuccess()
                for file in ["child.pid", "grandchild.pid"] {
                    let gone = try await cli.sh(
                        """
                        test -s \(file) || exit 2
                        pid=$(cat \(file)) || exit 2
                        case "$pid" in ''|*[!0-9]*) exit 2;; esac
                        for attempt in 1 2 3 4 5 6 7 8 9 10; do
                            if ! kill -0 "$pid" 2>/dev/null; then exit 0; fi
                            sleep 0.1
                        done
                        exit 1
                        """
                    ) { $0 }
                    #expect(gone.status.isSuccess, "The timed command's descendant must be gone")
                }
                return pid
            }
            let stopped = try await cli.run(
                executable: "/bin/kill",
                arguments: ["-0", String(unrelatedPID)],
                timeoutSeconds: 5
            )
            #expect(stopped.status.exitCode != 0)
        }
    }

    /** Real CLI refusals keep the operator diagnostic, rather than a wrapper error. */
    @Test
    func `preserves the real CLI refusal and readable stderr`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            let result = try await AppsDeploymentFixture.command(
                cli,
                "wendy app release </dev/null",
                timeoutSeconds: 5
            )
            #expect(result.status.exitCode == 2)
            #expect(!result.timedOut)
            #expect(result.stdout.isEmpty)
            #expect(result.readableStderr.contains("a release tag is required (--tag)"))
            #expect(!result.stderr.contains("E2E command timed out"))
        }
    }

    /** Known sensitive environment values are masked before the command recording is written. */
    @Test
    func `keeps a test token out of command recordings`() async throws {
        let recorder = try WendyE2ERecorder(filePath: #filePath, function: #function, line: #line)
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            // A generated test marker only, never an operator credential.
            let marker = "apps-command-test-" + UUID().uuidString
            var environment = cli.env
            environment["APPS_WATCHDOG_TEST_TOKEN"] = marker
            let privateSession = try await WendyE2ESession.begin(
                for: cli.machine,
                workingDirectory: cli.workingDirectory,
                env: environment,
                recorder: recorder
            )
            let result = try await AppsDeploymentFixture.command(
                privateSession,
                "printf '%s\\n' \"$APPS_WATCHDOG_TEST_TOKEN\"; printf '%s\\n' \"$APPS_WATCHDOG_TEST_TOKEN\" >&2",
                timeoutSeconds: 5
            )
            try await privateSession.end()
            guard result.status.isSuccess, result.stdout == marker + "\n",
                result.stderr == marker + "\n"
            else {
                throw AppsDeploymentFixture.Prerequisite(description: "Test marker command failed")
            }
            let recording = try String(contentsOfFile: recorder.recordPath, encoding: .utf8)
            // Do not put either the output or whole recording in captured assertion operands.
            guard !recording.contains(marker), recording.contains("<redacted>") else {
                throw AppsDeploymentFixture.Prerequisite(
                    description: "Test marker was not redacted"
                )
            }
        }
    }

    /** Private mode suppresses raw streams and argv even without a sensitive env key. */
    @Test
    func `keeps private command output out of persisted artifacts`() async throws {
        let recorder = try WendyE2ERecorder(filePath: #filePath, function: #function, line: #line)
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            // These markers exist only in argv/output, never in the session env.
            let stdoutMarker = "private-stdout-" + UUID().uuidString
            let stderrMarker = "private-stderr-" + UUID().uuidString
            let result = try await AppsDeploymentFixture.command(
                cli,
                "printf '%s' \(AppsDeploymentFixture.quote(stdoutMarker)); printf '%s' \(AppsDeploymentFixture.quote(stderrMarker)) >&2; exit 17",
                timeoutSeconds: 5,
                recording: .privateCommand
            )
            guard result.status.exitCode == 17, !result.timedOut,
                result.stdout == stdoutMarker, result.stderr == stderrMarker
            else {
                throw AppsDeploymentFixture.Prerequisite(
                    description: "Private control result mismatch"
                )
            }
            let directory = URL(fileURLWithPath: recorder.testDirectoryPath)
            let files = try FileManager.default.contentsOfDirectory(
                at: directory,
                includingPropertiesForKeys: nil
            )
            for file in files where !file.hasDirectoryPath {
                let content = try String(contentsOf: file, encoding: .utf8)
                guard !content.contains(stdoutMarker), !content.contains(stderrMarker) else {
                    throw AppsDeploymentFixture.Prerequisite(description: "Private data persisted")
                }
            }
            let recording = try String(contentsOfFile: recorder.recordPath, encoding: .utf8)
            guard recording.contains("<private>"), recording.contains("exited(17)"),
                recording.contains("Process ID:"), recording.contains("Duration:")
            else {
                throw AppsDeploymentFixture.Prerequisite(
                    description: "Private execution metadata missing"
                )
            }
        }
    }

}
