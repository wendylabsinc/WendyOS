import Testing

@testable import SwiftE2ETestingCLI

@Suite
struct ROS2InteropCommandTests {
    @Test
    func `preserves the host environment for Go cross-compilation`() {
        let environment = ROS2InteropCommandEnvironment.goCrossCompile(
            host: ["PATH": "/toolchain/bin", "HOME": "/runner/home", "GOARCH": "wrong"],
            architecture: "arm64"
        )

        #expect(environment["PATH"] == "/toolchain/bin")
        #expect(environment["HOME"] == "/runner/home")
        #expect(environment["CGO_ENABLED"] == "0")
        #expect(environment["GOOS"] == "linux")
        #expect(environment["GOARCH"] == "arm64")
    }

    @Test
    func `keeps the three ROS networking scopes distinct`() {
        #expect(
            ROS2InteropScope.allCases.map(\.rawValue) == [
                "loopback-only", "wider-discovery", "isolated-app",
            ]
        )
        #expect(ROS2InteropScope.loopbackOnly.dockerArguments == ["--network", "none"])
        #expect(ROS2InteropScope.widerDiscovery.dockerArguments.isEmpty)
        #expect(
            ROS2InteropScope.isolatedApp.dockerArguments == [
                "--network", "none", "--cap-add", "SYS_ADMIN", "--cap-add", "NET_ADMIN",
            ]
        )
        #expect(ROS2InteropScope.loopbackOnly.testEnvironment.isEmpty)
        #expect(
            ROS2InteropScope.widerDiscovery.testEnvironment["WENDY_ROS2_INTEROP_LOCALHOST_ONLY"]
                == "0"
        )
        #expect(
            ROS2InteropScope.widerDiscovery.testEnvironment["CYCLONEDDS_URI"]
                == ROS2InteropScope.cycloneConfiguration
        )
        #expect(ROS2InteropScope.isolatedApp.testEnvironment == ["WENDY_ROS2_INTEROP_NETNS": "1"])
        #expect(ROS2InteropScope.selection(scope: nil, pattern: nil) == ROS2InteropScope.allCases)
        #expect(ROS2InteropScope.selection(scope: nil, pattern: "^TestOne$") == [.loopbackOnly])
        #expect(ROS2InteropScope.selection(scope: .isolatedApp, pattern: nil) == [.isolatedApp])
    }

    @Test(arguments: ROS2InteropScope.allCases)
    func `requires every expected test to pass without skips`(scope: ROS2InteropScope) throws {
        let output = scope.requiredTests.map { "--- PASS: \($0) (1.00s)" }.joined(separator: "\n")
        try ROS2InteropTestResult(succeeds: true, exitCode: 0, timedOut: false, output: output)
            .requirePasses(scope.requiredTests, scope: scope)
    }

    @Test
    func `accepts a selected one-pass pattern when at least one test passes`() throws {
        try ROS2InteropTestResult(
            succeeds: true,
            exitCode: 0,
            timedOut: false,
            output: "--- PASS: TestROS2NodesReceiveTemperatureSamples (1.00s)"
        ).requirePasses([], scope: .loopbackOnly)
    }

    @Test
    func `rejects failed skipped empty timed-out and incomplete results`() {
        let cases = [
            ROS2InteropTestResult(
                succeeds: false,
                exitCode: 1,
                timedOut: false,
                output: "--- PASS: TestROS2NodesReceiveTemperatureSamples (1.00s)"
            ),
            ROS2InteropTestResult(
                succeeds: true,
                exitCode: 0,
                timedOut: false,
                output:
                    "--- PASS: TestROS2NodesReceiveTemperatureSamples (1.00s)\n--- SKIP: TestROS2NodesReceiveRawByteSamples"
            ),
            ROS2InteropTestResult(succeeds: true, exitCode: 0, timedOut: false, output: ""),
            ROS2InteropTestResult(
                succeeds: true,
                exitCode: 0,
                timedOut: false,
                output: "--- FAIL: TestROS2NodesReceiveTemperatureSamples (1.00s)"
            ),
            ROS2InteropTestResult(
                succeeds: true,
                exitCode: 0,
                timedOut: true,
                output: "--- PASS: TestROS2NodesReceiveTemperatureSamples (1.00s)"
            ),
            ROS2InteropTestResult(
                succeeds: true,
                exitCode: 0,
                timedOut: false,
                output: "--- PASS: TestROS2NodesReceiveTemperatureSamples (1.00s)"
            ),
        ]
        let expectations = [
            ROS2InteropScope.loopbackOnly.requiredTests,
            ROS2InteropScope.loopbackOnly.requiredTests,
            ROS2InteropScope.loopbackOnly.requiredTests,
            ROS2InteropScope.loopbackOnly.requiredTests,
            ROS2InteropScope.loopbackOnly.requiredTests,
            ROS2InteropScope.loopbackOnly.requiredTests,
        ]
        for (result, expected) in zip(cases, expectations) {
            #expect(throws: (any Error).self) {
                try result.requirePasses(expected, scope: .loopbackOnly)
            }
        }
    }
}
