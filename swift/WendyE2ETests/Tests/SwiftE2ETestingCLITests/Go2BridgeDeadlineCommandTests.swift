import Foundation
import Testing

@testable import SwiftE2ETestingCLI

@Suite
struct Go2BridgeDeadlineCommandTests {
    @Test
    func `keeps the existing image pin and all Patrol source controls exact`() throws {
        #expect(
            Go2BridgeDeadlineContract.base
                == "ros:humble-ros-base@sha256:d9f14e84747bea639a65e00cf871d2c68ae55385d2acf6239614de0cadb41dcc"
        )
        #expect(
            Go2BridgeDeadlineContract.patrolCases == [
                "strict", "gaps", "arrival", "route", "invalid",
            ]
        )

        let source = try String(
            contentsOf: repository.appendingPathComponent(
                "go/simulator/go2/examples/patrol/ros_app.py"
            ),
            encoding: .utf8
        )
        let plans = try Go2BridgeDeadlineContract.patrolPlans(source: source)
        #expect(
            plans.map(\.name) == [
                "normal", "drop-gaps-flag", "drop-arrival-flag", "skip-stamp-admission",
            ]
        )
        #expect(plans[0].source == source)
        #expect(!plans[1].source.contains(Go2BridgeDeadlineContract.patrolControls[0].before))
        #expect(!plans[2].source.contains(Go2BridgeDeadlineContract.patrolControls[1].before))
        #expect(plans[3].source.contains("return time.monotonic()"))
        #expect(plans[3].marker == "PATROL_ARRIVAL_REJECTS_ZERO")
        #expect(throws: (any Error).self) {
            try Go2BridgeDeadlineContract.patrolPlans(
                source: source.replacingOccurrences(
                    of: "allow_scan_gaps=args.allow_scan_gaps",
                    with: "allow_scan_gaps=True"
                )
            )
        }
    }

    @Test
    func `requires the complete normal Patrol journey and success marker`() {
        let record: [String: Any] = [
            "status": "passed",
            "cases": Go2BridgeDeadlineContract.patrolCases.map { ["case": $0] },
        ]
        #expect(
            Go2BridgeDeadlineContract.acceptsPatrol(
                name: "normal",
                exitCode: 0,
                timedOut: false,
                result: record,
                log: "PATROL_ROS_TRANSPORT_VERIFIED"
            )
        )
        #expect(
            !Go2BridgeDeadlineContract.acceptsPatrol(
                name: "normal",
                exitCode: 0,
                timedOut: false,
                result: record,
                log: ""
            )
        )
        var incomplete = record
        incomplete["cases"] = [["case": "strict"]]
        #expect(
            !Go2BridgeDeadlineContract.acceptsPatrol(
                name: "normal",
                exitCode: 0,
                timedOut: false,
                result: incomplete,
                log: "PATROL_ROS_TRANSPORT_VERIFIED"
            )
        )
    }

    @Test(arguments: Go2BridgeDeadlineContract.patrolControls)
    func `accepts only each Patrol control's intended live failure`(control: PatrolControl) {
        let result: [String: Any] = [
            "status": "failed", "assertion": control.marker + ": reproduced",
        ]
        let failure: [String: Any] = [
            "assertion": control.marker + ": reproduced",
            "subscriptions": [1, 1],
            "commands": [[1, ["x": 0.55]]],
        ]
        #expect(
            Go2BridgeDeadlineContract.acceptsPatrol(
                name: control.name,
                exitCode: 1,
                timedOut: false,
                result: result,
                log: "",
                failure: failure
            )
        )
        #expect(
            !Go2BridgeDeadlineContract.acceptsPatrol(
                name: control.name,
                exitCode: 124,
                timedOut: true,
                result: result,
                log: "",
                failure: failure
            )
        )
        #expect(
            !Go2BridgeDeadlineContract.acceptsPatrol(
                name: control.name,
                exitCode: 1,
                timedOut: false,
                result: result,
                log: "PATROL_ROS_TRANSPORT_VERIFIED",
                failure: failure
            )
        )
        var setupFailure = failure
        setupFailure["subscriptions"] = [0, 1]
        #expect(
            !Go2BridgeDeadlineContract.acceptsPatrol(
                name: control.name,
                exitCode: 1,
                timedOut: false,
                result: ["status": "failed", "assertion": "PATROL_DDS_DISCOVERY"],
                log: "",
                failure: setupFailure
            )
        )
    }

    @Test
    func `requires actual nonzero motion for the stamp admission control`() {
        let result: [String: Any] = [
            "status": "failed", "assertion": "PATROL_ARRIVAL_REJECTS_ZERO",
        ]
        let failure: [String: Any] = [
            "assertion": "PATROL_ARRIVAL_REJECTS_ZERO",
            "subscriptions": [1, 1],
            "commands": [[1, ["x": 0.0]]],
        ]
        #expect(
            !Go2BridgeDeadlineContract.acceptsPatrol(
                name: "skip-stamp-admission",
                exitCode: 1,
                timedOut: false,
                result: result,
                log: "",
                failure: failure
            )
        )
        var moving = failure
        moving["commands"] = [[1, ["x": 0.0]], [2, ["x": 0.55]]]
        #expect(
            Go2BridgeDeadlineContract.acceptsPatrol(
                name: "skip-stamp-admission",
                exitCode: 1,
                timedOut: false,
                result: result,
                log: "",
                failure: moving
            )
        )
    }

    @Test
    func `distinguishes the normal deadline run from its two deliberate failures`() {
        #expect(
            Go2BridgeDeadlineContract.acceptsDeadline(
                name: "normal",
                exitCode: 0,
                timedOut: false,
                log: "--- PASS: TestGo2BridgeROSDeadlines",
                result: ["status": "passed"]
            )
        )
        #expect(
            !Go2BridgeDeadlineContract.acceptsDeadline(
                name: "normal",
                exitCode: 0,
                timedOut: false,
                log: "--- PASS: TestGo2BridgeROSDeadlines\n--- SKIP: a required case",
                result: ["status": "passed"]
            )
        )

        let controls = [
            (
                "synchronous-posture",
                "delayed posture acknowledgement blocked concurrent ROS callbacks"
            ),
            ("disabled-move-lease", "move lease did not stop on the actual data channel"),
        ]
        for (name, reason) in controls {
            #expect(
                Go2BridgeDeadlineContract.acceptsDeadline(
                    name: name,
                    exitCode: 1,
                    timedOut: false,
                    log: "--- FAIL: TestGo2BridgeROSDeadlines\n\(reason)",
                    result: ["status": "failed"]
                )
            )
            #expect(
                !Go2BridgeDeadlineContract.acceptsDeadline(
                    name: name,
                    exitCode: 124,
                    timedOut: true,
                    log: "--- FAIL: TestGo2BridgeROSDeadlines\n\(reason)",
                    result: ["status": "failed"]
                )
            )
        }
    }

    @Test
    func `preserves the host environment and limits Go builds to supported architectures`() throws {
        let environment = try Go2BridgeDeadlineContract.goCrossCompileEnvironment(
            host: ["PATH": "/toolchain/bin", "HOME": "/runner", "GOARCH": "wrong"],
            architecture: "aarch64"
        )
        #expect(environment["PATH"] == "/toolchain/bin")
        #expect(environment["HOME"] == "/runner")
        #expect(environment["CGO_ENABLED"] == "0")
        #expect(environment["GOOS"] == "linux")
        #expect(environment["GOARCH"] == "arm64")
        #expect(throws: (any Error).self) {
            try Go2BridgeDeadlineContract.goCrossCompileEnvironment(
                host: [:],
                architecture: "riscv64"
            )
        }
    }

    @Test
    func `keeps the expert asset manifest matched to the locked source files`() throws {
        let manifestData = try Data(
            contentsOf: repository.appendingPathComponent(
                ".github/scripts/fixtures/g1-coke/expert-ci-input.json"
            )
        )
        let lockData = try Data(
            contentsOf: repository.appendingPathComponent(
                "Examples/G1CokeDemo/assets.lock.json"
            )
        )
        let manifest = try #require(
            JSONSerialization.jsonObject(with: manifestData) as? [String: Any]
        )
        let lock = try #require(JSONSerialization.jsonObject(with: lockData) as? [String: Any])
        let lockFiles = try #require(lock["files"] as? [String: [String: Any]])
        let expertFiles = lockFiles.filter { $0.key.hasPrefix("expert/") }
        let expected = Dictionary(
            uniqueKeysWithValues: expertFiles.map { name, value in
                (
                    value["path"] as? String ?? name,
                    ["bytes": value["bytes"], "sha256": value["sha256"]]
                )
            }
        )
        #expect(expertFiles.count == 7)
        #expect(manifest["files"] as? NSDictionary == expected as NSDictionary)
        #expect(
            manifest["total_bytes"] as? Int
                == expected.values.reduce(0) { total, file in
                    total + ((file["bytes"] as? Int) ?? 0)
                }
        )
        #expect(manifest["fetch_url"] is NSNull)
    }

    private var repository: URL {
        var url = URL(fileURLWithPath: #filePath)
        for _ in 0..<5 { url.deleteLastPathComponent() }
        return url
    }
}
