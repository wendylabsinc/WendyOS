import Foundation

enum Go2BridgeDeadlineContract {
    static let base =
        "ros:humble-ros-base@sha256:d9f14e84747bea639a65e00cf871d2c68ae55385d2acf6239614de0cadb41dcc"
    static let deadlineTest = "TestGo2BridgeROSDeadlines"
    static let patrolCases = ["strict", "gaps", "arrival", "route", "invalid"]

    static let patrolControls: [PatrolControl] = [
        PatrolControl(
            name: "drop-gaps-flag",
            caseName: "gaps",
            before: "allow_scan_gaps=args.allow_scan_gaps",
            after: "allow_scan_gaps=False",
            marker: "PATROL_GAPS_FLAG_FORWARD"
        ),
        PatrolControl(
            name: "drop-arrival-flag",
            caseName: "arrival",
            before: "ignore_capture_age=args.ignore_capture_age",
            after: "ignore_capture_age=False",
            marker: "PATROL_ARRIVAL_FLAG_FORWARD"
        ),
        PatrolControl(
            name: "skip-stamp-admission",
            caseName: "invalid",
            before:
                "        wall_ns = sensor_wall_ns(time.time_ns() if wall_ns is None else wall_ns)",
            after: "        if self.ignore_capture_age:\n            return time.monotonic()\n"
                + "        wall_ns = sensor_wall_ns(time.time_ns() if wall_ns is None else wall_ns)",
            marker: "PATROL_ARRIVAL_REJECTS_ZERO"
        ),
    ]

    static func patrolPlans(source: String) throws -> [PatrolSourcePlan] {
        var plans = [PatrolSourcePlan(name: "normal", caseName: nil, source: source, marker: nil)]
        for control in patrolControls {
            guard source.components(separatedBy: control.before).count == 2 else {
                throw Go2BridgeDeadlineError.sourceControlDrift(control.name)
            }
            plans.append(
                PatrolSourcePlan(
                    name: control.name,
                    caseName: control.caseName,
                    source: source.replacingOccurrences(of: control.before, with: control.after),
                    marker: control.marker
                )
            )
        }
        return plans
    }

    static func acceptsDeadline(
        name: String,
        exitCode: Int?,
        timedOut: Bool,
        log: String,
        result: [String: Any],
        failure: [String: Any]? = nil
    ) -> Bool {
        let passed = "--- PASS: \(deadlineTest)"
        let failed = "--- FAIL: \(deadlineTest)"
        if name == "normal" {
            return exitCode == 0 && !timedOut && log.contains(passed)
                && !log.contains("--- SKIP:") && result["status"] as? String == "passed"
        }

        let reason: String
        switch name {
        case "synchronous-posture":
            reason = "delayed posture acknowledgement blocked concurrent ROS callbacks"
        case "disabled-move-lease":
            reason = "move lease did not stop on the actual data channel"
        default:
            return false
        }
        return exitCode != nil && exitCode != 0 && !timedOut && log.contains(failed)
            && log.contains(reason) && result["status"] as? String == "failed"
    }

    static func acceptsPatrol(
        name: String,
        exitCode: Int?,
        timedOut: Bool,
        result: [String: Any],
        log: String,
        failure: [String: Any]? = nil
    ) -> Bool {
        if name == "normal" {
            let cases = (result["cases"] as? [[String: Any]])?.compactMap { $0["case"] as? String }
            return exitCode == 0 && !timedOut && result["status"] as? String == "passed"
                && cases == patrolCases && log.contains("PATROL_ROS_TRANSPORT_VERIFIED")
        }

        guard let control = patrolControls.first(where: { $0.name == name }),
            let failure,
            exitCode == 1,
            !timedOut,
            result["status"] as? String == "failed",
            (result["assertion"] as? String)?.hasPrefix(control.marker) == true,
            (failure["assertion"] as? String)?.hasPrefix(control.marker) == true,
            failure["subscriptions"] as? [Int] == [1, 1],
            !log.contains("PATROL_ROS_TRANSPORT_VERIFIED")
        else { return false }

        if name == "skip-stamp-admission" {
            let commands = failure["commands"] as? [[Any]] ?? []
            return commands.contains { pair in
                guard pair.count == 2, let command = pair[1] as? [String: Any] else { return false }
                return (command["x"] as? NSNumber)?.doubleValue == 0.55
            }
        }
        return true
    }

    static func goCrossCompileEnvironment(
        host: [String: String],
        architecture: String
    ) throws -> [String: String] {
        let goArchitecture: String
        switch architecture {
        case "aarch64", "arm64": goArchitecture = "arm64"
        case "x86_64", "amd64": goArchitecture = "amd64"
        default: throw Go2BridgeDeadlineError.unsupportedArchitecture(architecture)
        }
        var environment = host
        environment["GOOS"] = "linux"
        environment["GOARCH"] = goArchitecture
        environment["CGO_ENABLED"] = "0"
        return environment
    }
}

struct PatrolControl: Equatable {
    let name: String
    let caseName: String
    let before: String
    let after: String
    let marker: String
}

struct PatrolSourcePlan: Equatable {
    let name: String
    let caseName: String?
    let source: String
    let marker: String?
}

enum Go2BridgeDeadlineError: Error, CustomStringConvertible {
    case sourceControlDrift(String)
    case unsupportedArchitecture(String)
    case contractFailure(String)

    var description: String {
        switch self {
        case .sourceControlDrift(let name):
            "Patrol source control drift: \(name)"
        case .unsupportedArchitecture(let value):
            "Unsupported Docker architecture: \(value)"
        case .contractFailure(let value):
            value
        }
    }
}
