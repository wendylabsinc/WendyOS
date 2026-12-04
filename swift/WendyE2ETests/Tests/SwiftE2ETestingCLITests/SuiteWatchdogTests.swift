#if os(macOS) || os(Linux)
    import Foundation
    import Testing
    #if os(macOS)
        import Darwin
    #else
        import Glibc
    #endif
    @testable import SwiftE2ETestingCLI

    private final class SuiteWatchdogTestLocation: NSObject {}

    @Suite(.serialized) struct SuiteWatchdogTests {
        private func executable(_ name: String) throws -> URL {
            let candidates = [
                URL(fileURLWithPath: CommandLine.arguments[0]).deletingLastPathComponent(),
                Bundle(for: SuiteWatchdogTestLocation.self).bundleURL.deletingLastPathComponent(),
            ]
            return try #require(
                candidates.map { $0.appendingPathComponent(name) }.first {
                    FileManager.default.isExecutableFile(atPath: $0.path)
                }
            )
        }

        private func scratch() throws -> URL {
            let url = FileManager.default.temporaryDirectory.appendingPathComponent(
                "e2e-suite-watchdog-" + UUID().uuidString
            )
            try FileManager.default.createDirectory(at: url, withIntermediateDirectories: false)
            return url
        }

        private func run(
            _ command: [String],
            in directory: URL,
            timeout: Int = 2,
            environment: [String: String]? = nil
        ) throws -> CoverageIO.Output {
            try CoverageIO.execute(
                [
                    try executable("swift-e2e-testing").path, "_suite", "--timeout-seconds",
                    String(timeout),
                    "--timeout-path", directory.appendingPathComponent("timeout.json").path, "--",
                ] + command,
                cwd: directory,
                // Give the watchdog bytes that must never become suite stdin.
                input: Data("unexpected input\n".utf8),
                environment: environment
            )
        }

        private func noLease(_ directory: URL) throws {
            #expect(
                try FileManager.default.contentsOfDirectory(atPath: directory.path)
                    .allSatisfy { !$0.hasPrefix(".owned-process-") }
            )
        }

        private func receipt(_ directory: URL) throws -> [String: Any] {
            try #require(
                JSONSerialization.jsonObject(
                    with: Data(contentsOf: directory.appendingPathComponent("timeout.json"))
                ) as? [String: Any]
            )
        }

        private func absent(_ pids: [Int32]) async throws {
            let deadline = ContinuousClock.now.advanced(by: .seconds(2))
            while pids.contains(where: { kill($0, 0) == 0 || errno != ESRCH }) {
                try #require(.now < deadline, "An exact fixture PID survived watchdog return")
                try await Task.sleep(for: .milliseconds(10))
            }
        }

        @Test func `preserves bytes exit codes signal status and stdin EOF`() throws {
            let directory = try scratch()
            defer { try? FileManager.default.removeItem(at: directory) }
            let output = try run(
                [
                    "/bin/sh", "-c",
                    "if IFS= read -r line; then exit 99; fi; printf 'out\\000put'; printf 'err\\000put' >&2; exit 7",
                ],
                in: directory
            )
            #expect(output.status == 7)
            #expect(output.data == Data([111, 117, 116, 0, 112, 117, 116]))
            #expect(output.error == "err\0put")
            for (script, expected) in [("exit 124", Int32(124)), ("kill -TERM $$", 256 - SIGTERM)] {
                let result = try run(["/bin/sh", "-c", script], in: directory, timeout: 0)
                #expect(result.status == expected)
                #expect(
                    !FileManager.default.fileExists(
                        atPath: directory.appendingPathComponent("timeout.json").path
                    )
                )
            }
            try noLease(directory)
        }

        @Test func `natural leader exit preserves status and drains a remaining child`()
            async throws
        {
            let directory = try scratch()
            defer { try? FileManager.default.removeItem(at: directory) }
            let result = try run(
                [
                    "/bin/sh", "-c", "sleep 60 & printf '%s %s' $$ $!; exit 9",
                ],
                in: directory
            )
            #expect(result.status == 9)
            let pids = result.text.split(separator: " ").compactMap { Int32($0) }
            try #require(pids.count == 2)
            try await absent(pids)
            try noLease(directory)
        }

        @Test func `deadline stays a timeout when TERM handler exits zero`() async throws {
            let directory = try scratch()
            defer { try? FileManager.default.removeItem(at: directory) }
            let result = try run(
                [
                    "/bin/sh", "-c",
                    "trap 'exit 0' TERM; sleep 60 & printf '%s %s\\n' $$ $!; printf partial-error >&2; wait",
                ],
                in: directory,
                timeout: 1
            )
            #expect(result.status == 124)
            #expect(result.error.hasPrefix("partial-error"))
            let pids = result.text.split(separator: "\n")[0].split(separator: " ").compactMap {
                Int32($0)
            }
            try #require(pids.count == 2)
            try await absent(pids)
            let receipt = try receipt(directory)
            #expect(
                Set(receipt.keys) == [
                    "kind", "phase", "timeoutSeconds", "elapsedSeconds", "terminatedAt", "signal",
                    "exitStatus", "message",
                ]
            )
            #expect(receipt["kind"] as? String == "wendy-e2e-timeout")
            #expect(receipt["phase"] as? String == "swift test")
            #expect(receipt["exitStatus"] as? Int == 124)
            #expect(receipt["signal"] as? String == "SIGTERM")
            #expect((receipt["elapsedSeconds"] as? Double ?? 0) >= 1)
            try noLease(directory)
        }

        @Test func `TERM refusal gets thirty seconds before KILL and is reaped`() async throws {
            let directory = try scratch()
            defer { try? FileManager.default.removeItem(at: directory) }
            let start = ContinuousClock.now
            let result = try run(
                [
                    "/bin/sh", "-c", "trap '' TERM; printf '%s\\n' $$; exec sleep 90",
                ],
                in: directory,
                timeout: 1
            )
            #expect(result.status == 124)
            #expect(start.duration(to: .now) >= .seconds(31))
            #expect(start.duration(to: .now) < .seconds(40))
            let pid = try #require(Int32(result.text.split(separator: "\n")[0]))
            try await absent([pid])
            let receipt = try receipt(directory)
            #expect(receipt["signal"] as? String == "SIGKILL")
            try noLease(directory)
        }

        @Test func `launch failure removes its private lease`() throws {
            let directory = try scratch()
            defer { try? FileManager.default.removeItem(at: directory) }
            let output = try run(["/missing-e2e-suite-command"], in: directory)
            #expect(output.status != 0)
            #expect(!output.error.isEmpty)
            try noLease(directory)
        }

        @Test func `real Swift suite preserves success and revokes escaped command supervisors`()
            async throws
        {
            let directory = try scratch()
            defer { try? FileManager.default.removeItem(at: directory) }
            let tests = directory.appendingPathComponent("Tests/WatchdogFixture")
            try FileManager.default.createDirectory(at: tests, withIntermediateDirectories: true)
            try """
            // swift-tools-version: 6.1
            import PackageDescription
            let package = Package(name: "WatchdogFixture", targets: [.testTarget(name: "WatchdogFixture")])
            """.write(
                to: directory.appendingPathComponent("Package.swift"),
                atomically: true,
                encoding: .utf8
            )
            try #"""
            import Foundation
            import Testing
            @Test func actualSuite() throws {
                let env = ProcessInfo.processInfo.environment
                    guard ["blocking", "crash"].contains(env["WATCHDOG_FIXTURE"] ?? "") else { #expect(2 + 2 == 4); return }
                let command = Process()
                command.executableURL = URL(fileURLWithPath: env["WATCHDOG_RUNNER"]!)
                let control = URL(fileURLWithPath: env["WATCHDOG_CONTROL"]!)
                command.arguments = [control.path]
                let input = Pipe()
                command.standardInput = input
                try command.run()
                let pids = "\(ProcessInfo.processInfo.processIdentifier) \(command.processIdentifier)"
                try pids.write(to: control.appendingPathComponent("supervisors"), atomically: true, encoding: .utf8)
                let shell = "sleep 60 & printf '%s %s' $$ $! > \"$WATCHDOG_CONTROL/children\"; wait"
                let request: [String: Any] = ["arguments": ["/bin/sh", "-c", shell], "timeoutSeconds": 60]
                try input.fileHandleForWriting.write(contentsOf: JSONSerialization.data(withJSONObject: request))
                try input.fileHandleForWriting.close()
                    if env["WATCHDOG_FIXTURE"] == "crash" {
                        let deadline = Date().addingTimeInterval(3)
                        while !FileManager.default.fileExists(atPath: control.appendingPathComponent("children").path) {
                            guard Date() < deadline else { throw CocoaError(.fileReadNoSuchFile) }
                            Thread.sleep(forTimeInterval: 0.01)
                        }
                        exit(17)
                    }
                command.waitUntilExit()
                #expect(command.terminationStatus == 0)
            }
            """#.write(
                to: tests.appendingPathComponent("Fixture.swift"),
                atomically: true,
                encoding: .utf8
            )
            let invocation = [
                "swift", "test", "--package-path", directory.path, "--no-parallel",
                "--xunit-output", directory.appendingPathComponent("results.xml").path,
            ]
            let success = try run(invocation, in: directory, timeout: 120)
            try #require(success.status == 0, Comment(rawValue: success.text + success.error))
            let xml = try #require(
                ["results.xml", "results-swift-testing.xml"].map {
                    directory.appendingPathComponent($0)
                }.first {
                    ((try? String(contentsOf: $0, encoding: .utf8)) ?? "").contains("actualSuite")
                }
            )
            #expect(try String(contentsOf: xml, encoding: .utf8).contains("failures=\"0\""))
            for mode in ["crash", "blocking"] {
                let control = directory.appendingPathComponent(mode)
                try FileManager.default.createDirectory(
                    at: control,
                    withIntermediateDirectories: false
                )
                var env = ProcessInfo.processInfo.environment
                env["WATCHDOG_FIXTURE"] = mode
                env["WATCHDOG_CONTROL"] = control.path
                env["WATCHDOG_RUNNER"] = try executable("wendy-e2e-process").path
                let timeout = try run(
                    invocation + ["--skip-build"],
                    in: directory,
                    timeout: mode == "blocking" ? 3 : 15,
                    environment: env
                )
                if mode == "blocking" {
                    #expect(timeout.status == 124, Comment(rawValue: timeout.error + timeout.text))
                    #expect(
                        timeout.text.contains(
                            "Owned command supervisors released their suite leases"
                        )
                    )
                } else {
                    #expect(timeout.status != 0 && timeout.status != 124)
                    #expect(
                        !FileManager.default.fileExists(
                            atPath: directory.appendingPathComponent("timeout.json").path
                        )
                    )
                }
                var pids: [Int32] = []
                for name in ["supervisors", "children"] {
                    let text = try String(
                        contentsOf: control.appendingPathComponent(name),
                        encoding: .utf8
                    )
                    let recorded = text.split(separator: " ").compactMap { Int32($0) }
                    try #require(recorded.count == 2)
                    pids += recorded
                }
                try await absent(pids)
                try noLease(directory)
            }
        }
    }
#endif
