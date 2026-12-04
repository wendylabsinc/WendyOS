#if os(macOS) || os(Linux)
    import Foundation
    import Testing
    import WendyE2ETesting
    @testable import SwiftE2ETestingCLI

    @Suite
    struct RunnerOwnershipTests {
        private let runner = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
            .deletingLastPathComponent()
            .deletingLastPathComponent().deletingLastPathComponent().appendingPathComponent(
                "Scripts/E2ETest.sh"
            )

        @Test func `SSH command preserves quoted CLI paths through the login shell`() async throws {
            let runnerSource = try String(contentsOf: runner, encoding: .utf8)
            let start = try #require(runnerSource.range(of: "shell_quote() {"))
            let end = try #require(runnerSource[start.upperBound...].range(of: "\n}"))
            let quote = runnerSource[start.lowerBound..<end.upperBound]
            let root = try CoverageIO.temporaryDirectory()
            defer { try? FileManager.default.removeItem(at: root) }
            let session = try await WendyE2ESession.begin(for: .current)
            // run_cli_command quotes the entire bash -lc payload after the caller
            // has already quoted each argument. Use both actual shell parsers.
            let script = #"""
                \#(quote)
                payload="printf '%s' $(shell_quote "$1")"
                /bin/sh -c "bash -c $(shell_quote "$payload")"
                """#
            let path = "CLI fixtures/owner's lab/device-cache.json"
            let result = try await session.run(
                executable: "/bin/bash",
                arguments: ["-eu", "-c", script, "bash", path],
                environment: ["HOME": root.path, "PATH": "/usr/bin:/bin"],
                timeoutSeconds: 5
            )
            #expect(result.status.exitCode == 0)
            #expect(result.stderr.isEmpty)
            #expect(result.stdout == path)
        }

        @Test func `ambient socket refuses an explicit cache target before build`() async throws {
            let root = try CoverageIO.temporaryDirectory()
            defer { try? FileManager.default.removeItem(at: root) }
            let session = try await WendyE2ESession.begin(for: .current)
            let result = try await session.run(
                executable: "/bin/bash",
                arguments: [
                    runner.path, "--output-dir", root.path, "--device-cache-fixture",
                    root.appendingPathComponent("seed").path,
                    "--device-address", "cache-test.local", "--no-managed-agent",
                ],
                environment: [
                    "PATH": "/usr/bin:/bin", "HOME": root.path,
                    "WENDY_AGENT_SOCKET": root.appendingPathComponent("unused.sock").path,
                ],
                timeoutSeconds: 5
            )
            #expect(result.status.exitCode == 64)
            #expect(result.stderr.contains("unset WENDY_AGENT_SOCKET"))
            #expect(!result.stdout.contains("Building"))
            #expect(try FileManager.default.contentsOfDirectory(atPath: root.path).isEmpty)
        }

        @Test func `a limited cache run requires explicit auth before contacting an SSH CLI host`()
            async throws
        {
            let root = try CoverageIO.temporaryDirectory()
            defer { try? FileManager.default.removeItem(at: root) }
            let ssh = root.appendingPathComponent("ssh")
            let called = root.appendingPathComponent("called")
            try Data("#!/bin/sh\ntouch \"$HOME/called\"\nexit 97\n".utf8).write(to: ssh)
            try FileManager.default.setAttributes(
                [.posixPermissions: 0o700],
                ofItemAtPath: ssh.path
            )
            let session = try await WendyE2ESession.begin(for: .current)
            let result = try await session.run(
                executable: "/bin/bash",
                arguments: [
                    runner.path, "--output-dir", root.path, "--run-id", "missing-cache",
                    "--cli-address", "fixture.invalid",
                    "--cli-repo-dir", "/fixture", "--device-address", "cache-test.local",
                    "--device-cache-fixture", "/fixture/seed", "--no-managed-agent",
                ],
                environment: [
                    "PATH": root.path + ":/usr/bin:/bin", "HOME": root.path,
                    "WENDY_E2E_LAN_READ_ONLY": "true",
                ],
                // The launcher writes the attempt receipt, including Git and toolchain metadata, on exit.
                timeoutSeconds: 60,
                recording: .privateCommand
            )
            #expect(result.status.exitCode == 1 && !result.timedOut)
            #expect((result.stdout + result.stderr).contains("explicit limited --cli-auth-config"))
            #expect(!FileManager.default.fileExists(atPath: called.path))
            let receipt = try Data(
                contentsOf: root.appendingPathComponent("missing-cache/attempt.json")
            )
            let attempt = try #require(
                JSONSerialization.jsonObject(with: receipt) as? [String: Any]
            )
            #expect(attempt["attemptID"] as? String == "missing-cache")
            #expect(attempt["exitStatus"] as? Int == 1)
        }

        @Test func `only owned macOS Agent cleanup invokes quit and opens its log`() async throws {
            let root = try CoverageIO.temporaryDirectory()
            defer { try? FileManager.default.removeItem(at: root) }
            let source = try String(contentsOf: runner, encoding: .utf8)
            let start = try #require(source.range(of: "\nstop_managed_agent() {\n")).lowerBound
            let end = try #require(source[start...].range(of: "\n}\n")).upperBound
            // Exercise the shipped function without starting an Agent or invoking the host app's Quit.sh.
            let script =
                String(source[start..<end])
                + "\nmanaged_agent_is_macos() { return 0; }\nstop_managed_agent\n"
            let quit = root.appendingPathComponent("swift/Scripts/Quit.sh")
            let log = root.appendingPathComponent("run/managed-agent/quit.log")
            let marker = root.appendingPathComponent("quit-called")
            let files = FileManager.default
            try files.createDirectory(
                at: quit.deletingLastPathComponent(),
                withIntermediateDirectories: true
            )
            try Data(
                "#!/bin/sh\nprintf quit > \"$REPO_DIR/quit-called\"\nprintf 'owned quit\\n'\n".utf8
            ).write(to: quit)
            try files.setAttributes([.posixPermissions: 0o700], ofItemAtPath: quit.path)
            let session = try await WendyE2ESession.begin(for: .current)
            func stop(owned: Bool) async throws {
                let result = try await session.run(
                    executable: "/bin/bash",
                    arguments: ["-eu", "-c", script],
                    environment: [
                        "PATH": "/usr/bin:/bin", "HOME": root.path, "REPO_DIR": root.path,
                        "RUN_DIR": root.appendingPathComponent("run").path,
                        "MANAGED_AGENT": owned ? "true" : "false",
                    ],
                    timeoutSeconds: 5
                )
                #expect(result.status.exitCode == 0)
                #expect(result.stderr.isEmpty)
                #expect(files.fileExists(atPath: marker.path) == owned)
                #expect(files.fileExists(atPath: log.path) == owned)
            }
            try await stop(owned: false)
            try files.createDirectory(
                at: log.deletingLastPathComponent(),
                withIntermediateDirectories: true
            )
            try await stop(owned: false)
            try await stop(owned: true)
            #expect(try String(contentsOf: log, encoding: .utf8) == "owned quit\n")
        }
    }
#endif
