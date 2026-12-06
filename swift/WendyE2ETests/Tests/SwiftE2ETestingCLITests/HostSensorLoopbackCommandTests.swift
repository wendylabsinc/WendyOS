import Foundation
import Testing
import WendyE2ETesting

@testable import SwiftE2ETestingCLI

#if os(macOS) || os(Linux)
    @Suite(.serialized)
    struct HostSensorLoopbackCommandTests {
        @Test
        func `successful host verdict requires successful CLI exit and exact scope line`()
            async throws
        {
            let fixture = try Fixture()
            let outcome = await HostSensorLoopbackCheck.run(
                wendy: fixture.wendy.path,
                device: "fixture.local",
                scope: "video-audio",
                script: "fixture script",
                environment: fixture.environment(mode: "pass")
            )

            #expect(outcome.exitCode == 0)
            #expect(outcome.output.contains("PASS: host sensor loopback support (video-audio)"))
            let arguments = try fixture.arguments()
            #expect(
                Array(arguments.prefix(7)) == [
                    "device", "shell", "--device", "fixture.local", "--", "sh", "-c",
                ]
            )
            #expect(Array(arguments.suffix(2)) == ["--", "video-audio"])
        }

        @Test
        func `nonzero CLI exit cannot pass with a PASS line`() async throws {
            let fixture = try Fixture()
            let outcome = await HostSensorLoopbackCheck.run(
                wendy: fixture.wendy.path,
                device: "fixture.local",
                scope: "video",
                script: "fixture script",
                environment: fixture.environment(mode: "exit-seven")
            )

            #expect(outcome.exitCode == 1)
            #expect(outcome.output.contains("PASS: host sensor loopback support (video)"))
        }

        @Test
        func `successful CLI exit without the exact PASS line fails`() async throws {
            let fixture = try Fixture()
            let outcome = await HostSensorLoopbackCheck.run(
                wendy: fixture.wendy.path,
                device: "fixture.local",
                scope: "video",
                script: "fixture script",
                environment: fixture.environment(mode: "no-verdict")
            )

            #expect(outcome.exitCode == 1)
            #expect(outcome.output.contains("without a successful loopback verdict"))
        }

        @Test
        func `device shell timeout is bounded and reported`() async throws {
            let fixture = try Fixture()
            let outcome = await HostSensorLoopbackCheck.run(
                wendy: fixture.wendy.path,
                device: "fixture.local",
                scope: "video",
                script: "fixture script",
                timeoutSeconds: 1,
                environment: fixture.environment(mode: "hang")
            )

            #expect(outcome.exitCode == 1)
            #expect(outcome.output.contains("device host loopback check exceeded 1s"))
        }

        @Test
        func `invalid scope is rejected before starting the CLI`() async throws {
            let fixture = try Fixture()
            let outcome = await HostSensorLoopbackCheck.run(
                wendy: fixture.wendy.path,
                device: "fixture.local",
                scope: "audio",
                script: "fixture script",
                environment: fixture.environment(mode: "pass")
            )

            #expect(outcome.exitCode == 2)
            #expect(!FileManager.default.fileExists(atPath: fixture.argumentsPath.path))
        }
    }

    @Suite(.serialized)
    struct HostSensorLoopbackDispatcherTests {
        @Test
        func `supported boards dispatch exact audio and video scopes to Swift`() async throws {
            for (deviceType, expectedScope) in [
                ("dragonwing-iq-9075", "video-audio"),
                ("dragonwing-iq-8275", "video-audio"),
                ("arduino-uno-q", "video-audio"),
                ("orange-pi-5-pro", "video-audio"),
                ("jetson-orin-nano", "video"),
                ("jetson-agx-thor", "video"),
                ("jetson-agx-orin", "video"),
                ("jetson-agx-orin-emmc", "video"),
            ] {
                let fixture = try Fixture()
                let result = try await fixture.run(deviceType: deviceType)
                #expect(result.status.isSuccess)
                let arguments = try fixture.swiftArguments()
                #expect(arguments.first == "run")
                #expect(arguments.contains("swift-e2e-testing"))
                #expect(arguments.contains("_host-sensor-loopback"))
                #expect(arguments[arguments.firstIndex(of: "--scope")! + 1] == expectedScope)
                #expect(arguments[arguments.firstIndex(of: "--device")! + 1] == "fixture.local")
                #expect(
                    arguments[arguments.firstIndex(of: "--script")! + 1].hasSuffix(
                        ".github/ci-tests/host-sensor-loopback/check.sh"
                    )
                )
            }
        }

        @Test
        func `nonzero Swift check cannot be reported as a pass`() async throws {
            let fixture = try Fixture()
            let result = try await fixture.run(swiftExit: "7")

            #expect(result.status.isFailure)
            #expect(result.stdout.contains("1 failed"))
        }

        @Test
        func `missing Swift verdict cannot be reported as a pass`() async throws {
            let fixture = try Fixture()
            let result = try await fixture.run(swiftOutput: "none")

            #expect(result.status.isFailure)
            #expect(result.stdout.contains("1 failed"))
        }

        @Test
        func `unknown board type fails before the Swift check starts`() async throws {
            for deviceType in ["", "future-board"] {
                let fixture = try Fixture()
                let result = try await fixture.run(deviceType: deviceType)
                #expect(result.status.isFailure)
                #expect(!FileManager.default.fileExists(atPath: fixture.swiftArgumentsPath.path))
            }
        }

        @Test
        func `missing OS identity fails before the Swift check starts`() async throws {
            let fixture = try Fixture()
            let result = try await fixture.run(deviceOS: "")

            #expect(result.status.isFailure)
            #expect(result.stdout.contains("Cannot identify device OS"))
            #expect(!FileManager.default.fileExists(atPath: fixture.swiftArgumentsPath.path))
        }

        @Test
        func `known unsupported platforms skip without invoking Swift`() async throws {
            for environment in [
                ("linux", "dragonwing-iq-9075"),
                ("darwin", "dragonwing-iq-9075"),
                ("ubuntu", "dragonwing-iq-9075"),
                ("wendyos", "raspberry-pi-5"),
            ] {
                let fixture = try Fixture()
                let result = try await fixture.run(
                    deviceOS: environment.0,
                    deviceType: environment.1
                )
                #expect(result.status.isSuccess)
                #expect(result.stdout.contains("1 skipped"))
                #expect(!FileManager.default.fileExists(atPath: fixture.swiftArgumentsPath.path))
            }
        }

        @Test
        func `missing Swift toolchain fails rather than falling back to Python`() async throws {
            let fixture = try Fixture(includeSwift: false)
            let result = try await fixture.run()

            #expect(result.status.isFailure)
            #expect(result.stdout.contains("Swift is required for host loopback verification"))
            #expect(!FileManager.default.fileExists(atPath: fixture.swiftArgumentsPath.path))
        }
    }

    private final class Fixture: Sendable {
        let root: URL
        let harness: URL
        let fixtureDirectory: URL
        let bin: URL
        let wendy: URL
        let argumentsPath: URL
        let swiftArgumentsPath: URL

        init(includeSwift: Bool = true) throws {
            root = FileManager.default.temporaryDirectory
                .appendingPathComponent("host-loopback-command-\(UUID().uuidString)")
            harness = root.appendingPathComponent("go/scripts/test-ci.sh")
            fixtureDirectory = root.appendingPathComponent(".github/ci-tests/host-sensor-loopback")
            bin = root.appendingPathComponent("bin")
            wendy = root.appendingPathComponent("wendy")
            argumentsPath = root.appendingPathComponent("wendy-arguments.txt")
            swiftArgumentsPath = root.appendingPathComponent("swift-arguments.txt")
            try FileManager.default.createDirectory(
                at: harness.deletingLastPathComponent(),
                withIntermediateDirectories: true
            )
            try FileManager.default.createDirectory(
                at: fixtureDirectory,
                withIntermediateDirectories: true
            )
            try FileManager.default.createDirectory(at: bin, withIntermediateDirectories: true)
            let repository = URL(fileURLWithPath: #filePath)
                .deletingLastPathComponent()  // Tests/SwiftE2ETestingCLITests
                .deletingLastPathComponent()  // Tests
                .deletingLastPathComponent()  // WendyE2ETests
                .deletingLastPathComponent()  // swift
                .deletingLastPathComponent()  // repo root
            try FileManager.default.copyItem(
                at: repository.appendingPathComponent("go/scripts/test-ci.sh"),
                to: harness
            )
            try FileManager.default.copyItem(
                at: repository.appendingPathComponent(
                    ".github/ci-tests/host-sensor-loopback/check.sh"
                ),
                to: fixtureDirectory.appendingPathComponent("check.sh")
            )
            try Self.write(
                #"""
                #!/bin/sh
                if [ "$1" = "device" ] && [ "$2" = "info" ]; then
                    printf '{"os":"%s","deviceType":"%s"}\n' "${DEVICE_OS-wendyos}" "${DEVICE_TYPE-dragonwing-iq-9075}"
                    exit 0
                fi
                if [ "$1" = "device" ] && [ "$2" = "shell" ]; then
                    printf '%s\n' "$@" > "$WENDY_ARGUMENTS"
                    scope=""
                    for argument in "$@"; do scope="$argument"; done
                    case "${WENDY_MODE:-pass}" in
                      pass) printf 'PASS: host sensor loopback support (%s)\r\n' "$scope" ;;
                      exit-seven) printf 'PASS: host sensor loopback support (%s)\r\n' "$scope"; exit 7 ;;
                      no-verdict) echo "host check finished" ;;
                      hang) sleep 5 ;;
                    esac
                    exit 0
                fi
                echo "unexpected wendy argv" >&2
                exit 99
                """#,
                to: wendy
            )
            if includeSwift {
                let swift = bin.appendingPathComponent("swift")
                try Self.write(
                    #"""
                    #!/bin/sh
                    if [ "$1" = "--version" ]; then echo "Swift version fixture"; exit 0; fi
                    printf '%s\n' "$@" > "$SWIFT_ARGUMENTS"
                    if [ "${SWIFT_OUTPUT:-pass}" = "pass" ]; then
                        scope="video-audio"
                        previous=""
                        for argument in "$@"; do
                            if [ "$previous" = "--scope" ]; then scope="$argument"; fi
                            previous="$argument"
                        done
                        echo "PASS: host sensor loopback support ($scope)"
                    else
                        echo "FAIL: host shell returned without a successful loopback verdict" >&2
                        exit 1
                    fi
                    exit "${SWIFT_EXIT:-0}"
                    """#,
                    to: swift
                )
                try Self.write("#!/bin/sh\nexit 0\n", to: bin.appendingPathComponent("swiftly"))
            } else {
                try Self.write(
                    "#!/bin/sh\n[ \"$1\" = \"--version\" ] && exit 127\nexit 0\n",
                    to: bin.appendingPathComponent("swift")
                )
            }
        }

        var environment: [String: String] {
            [
                "PATH": "\(bin.path):/usr/bin:/bin",
                "WENDY_ARGUMENTS": argumentsPath.path,
                "SWIFT_ARGUMENTS": swiftArgumentsPath.path,
            ]
        }

        func environment(mode: String) -> [String: String] {
            var result = environment
            result["WENDY_MODE"] = mode
            return result
        }

        func arguments() throws -> [String] {
            try String(contentsOf: argumentsPath, encoding: .utf8)
                .split(separator: "\n")
                .map(String.init)
        }

        func run(
            deviceOS: String? = nil,
            deviceType: String? = nil,
            swiftExit: String? = nil,
            swiftOutput: String? = nil
        ) async throws -> WendyE2EShellResult {
            var environment = self.environment
            environment["DEVICE_OS"] = deviceOS
            environment["DEVICE_TYPE"] = deviceType
            environment["SWIFT_EXIT"] = swiftExit
            environment["SWIFT_OUTPUT"] = swiftOutput
            let launchEnvironment = environment
            return try await WendyE2ESession.with(.current) { session in
                try await session.run(
                    executable: "/bin/bash",
                    arguments: [
                        harness.path, "-w", wendy.path, "-h", "fixture.local", "-t",
                        "host-sensor-loopback",
                    ],
                    environment: launchEnvironment,
                    timeoutSeconds: 15,
                    recording: .privateCommand
                )
            }
        }

        func swiftArguments() throws -> [String] {
            try String(contentsOf: swiftArgumentsPath, encoding: .utf8)
                .split(separator: "\n")
                .map(String.init)
        }

        private static func write(_ source: String, to path: URL) throws {
            try source.write(to: path, atomically: true, encoding: .utf8)
            try FileManager.default.setAttributes(
                [.posixPermissions: 0o700],
                ofItemAtPath: path.path
            )
        }

        deinit {
            try? FileManager.default.removeItem(at: root)
        }
    }

#endif
