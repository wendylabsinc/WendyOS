import Foundation
import Testing

/// Producer scripts validate the complete observation and finish cleanup before
/// returning a marker. Only the positive contract assertion belongs in the
/// issue scope; command failures and ambiguous receipts remain ordinary errors.
enum AuthModesKnownIssues {
    enum InvalidObservation: Error {
        case commandFailed
        case unexpectedMarkers
    }

    static func contractPassed(
        commandSucceeded: Bool,
        stdout: String,
        stderr: String,
        defect: String,
        correct: String
    ) throws -> Bool {
        guard commandSucceeded && stderr.isEmpty else {
            throw InvalidObservation.commandFailed
        }
        let lines = stdout.split(separator: "\n")
        let defects = lines.filter { $0 == defect }.count
        let passes = lines.filter { $0 == correct }.count
        guard defects + passes == 1,
            stdout.components(separatedBy: defect).count - 1 == defects,
            stdout.components(separatedBy: correct).count - 1 == passes
        else {
            throw InvalidObservation.unexpectedMarkers
        }
        return passes == 1
    }

    static func desktopClose(commandSucceeded: Bool, stdout: String, stderr: String) throws {
        let passed = try contractPassed(
            commandSucceeded: commandSucceeded,
            stdout: stdout,
            stderr: stderr,
            defect: "AUTH_MODES_DESKTOP_MANIFEST_ROUTE",
            correct: "DESKTOP_CLOSE_CONTRACT_PASSED"
        )
        withKnownIssue(
            "[WDY-4446 — wendy install rejects the documented Linux Desktop and Headless Mac targets](https://linear.app/wendylabsinc/issue/WDY-4446/wendy-install-rejects-the-documented-linux-desktop-and-headless-mac)"
        ) {
            #expect(passed)
        }
    }

    static func warmDiscovery(commandSucceeded: Bool, stdout: String, stderr: String) throws {
        let passed = try contractPassed(
            commandSucceeded: commandSucceeded,
            stdout: stdout,
            stderr: stderr,
            defect: "AUTH_MODES_WARM_DISCOVERY_LOST_CLOSED",
            correct: "WARM_DISCOVERY_CLOSED_CONTRACT_PASSED"
        )
        withKnownIssue(
            "[WDY-4450 — Repeated LAN discovery drops the Closed marker for a trusted device](https://linear.app/wendylabsinc/issue/WDY-4450/repeated-lan-discovery-drops-the-closed-marker-for-a-trusted-device)"
        ) {
            #expect(passed)
        }
    }
}
