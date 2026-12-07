import Foundation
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

    @Test
    func `validates complete ROS2 observations in Swift`() throws {
        let now = Date(timeIntervalSince1970: 1_800_000_000)
        let output = try Self.observationOutput(now: now)
        try ROS2InteropObservationContract.validate(output, scope: .loopbackOnly, now: now)
        try ROS2InteropObservationContract.validate(output, scope: .widerDiscovery, now: now)
    }

    @Test
    func `rejects missing raw samples and malformed temperature observations`() throws {
        let now = Date(timeIntervalSince1970: 1_800_000_000)
        let output = try Self.observationOutput(now: now)
        let withoutRaw =
            output
            .split(separator: "\n")
            .filter { !$0.contains("\"scenario\":\"raw-bytes\"") }
            .joined(separator: "\n")
        #expect(throws: (any Error).self) {
            try ROS2InteropObservationContract.validate(
                withoutRaw,
                scope: .loopbackOnly,
                now: now
            )
        }

        var failedSubscriberLines = output.split(separator: "\n").map(String.init)
        let rawIndex = try #require(
            failedSubscriberLines.firstIndex { $0.contains("\"scenario\":\"raw-bytes\"") }
        )
        failedSubscriberLines[rawIndex] = failedSubscriberLines[rawIndex]
            .replacingOccurrences(
                of: "\"scenario\":\"raw-bytes\"",
                with: "\"scenario\":\"raw-bytes\",\"subscriber_error\":\"timed out\""
            )
        #expect(throws: (any Error).self) {
            try ROS2InteropObservationContract.validate(
                failedSubscriberLines.joined(separator: "\n"),
                scope: .loopbackOnly,
                now: now
            )
        }

        var malformedLines = output.split(separator: "\n").map(String.init)
        let temperatureIndex = try #require(
            malformedLines.firstIndex { $0.contains("\"scenario\":\"temperature\"") }
        )
        malformedLines[temperatureIndex] = malformedLines[temperatureIndex]
            .replacingOccurrences(of: "\"variance\":0.25", with: "\"variance\":0.5")
        let malformed = malformedLines.joined(separator: "\n")
        #expect(throws: (any Error).self) {
            try ROS2InteropObservationContract.validate(
                malformed,
                scope: .loopbackOnly,
                now: now
            )
        }

        var wrongFloorLines = output.split(separator: "\n").map(String.init)
        let farAheadIndex = try #require(
            wrongFloorLines.firstIndex { $0.contains("\"order\":\"writer_far_ahead\"") }
        )
        wrongFloorLines[farAheadIndex] = wrongFloorLines[farAheadIndex]
            .replacingOccurrences(of: "\"floor\":400", with: "\"floor\":399")
        #expect(throws: (any Error).self) {
            try ROS2InteropObservationContract.validate(
                wrongFloorLines.joined(separator: "\n"),
                scope: .loopbackOnly,
                now: now
            )
        }
    }

    private static func observationOutput(now: Date) throws -> String {
        let second = Int(now.timeIntervalSince1970) - 10
        var lines: [String] = []
        for rmw in ["rmw_cyclonedds_cpp", "rmw_fastrtps_cpp"] {
            for reliability in ["reliable", "best_effort"] {
                for order in ["subscriber_first", "writer_far_ahead"] {
                    let floor = order == "writer_far_ahead" ? 400 : 0
                    let frameID = "frame-\(rmw)-\(reliability)-\(order)"
                    let messages: [[String: Any]] = (1...25).map { offset in
                        [
                            "frame_id": frameID,
                            "sec": second,
                            "temperature": floor + offset,
                            "variance": 0.25,
                        ]
                    }
                    let records: [[String: Any]] =
                        messages + [
                            [
                                "graph": [
                                    "types": ["sensor_msgs/msg/Temperature"],
                                    "publishers": 1,
                                ]
                            ]
                        ]
                    lines.append(
                        try Self.observationLine([
                            "schema_version": 1,
                            "scenario": "temperature",
                            "rmw": rmw,
                            "reliability": reliability,
                            "order": order,
                            "frame_id": frameID,
                            "floor": floor,
                            "subscriber_succeeded": true,
                            "records": records,
                        ])
                    )
                }
            }
            let rawMessages: [[String: Any]] = (1...5).map { length in
                [
                    "data": (0..<length).map { length * 16 + $0 },
                    "data_offset": 0,
                    "dim": [] as [Any],
                ]
            }
            lines.append(
                try Self.observationLine([
                    "schema_version": 1,
                    "scenario": "raw-bytes",
                    "rmw": rmw,
                    "subscriber_succeeded": true,
                    "records": rawMessages,
                ])
            )
        }
        return lines.joined(separator: "\n")
    }

    private static func observationLine(_ value: [String: Any]) throws -> String {
        let data = try JSONSerialization.data(withJSONObject: value, options: [.sortedKeys])
        return ROS2InteropObservationContract.marker + String(decoding: data, as: UTF8.self)
    }
}
