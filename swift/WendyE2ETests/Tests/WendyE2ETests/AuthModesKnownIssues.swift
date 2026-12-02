import Foundation
import Testing

/// Launch fixtures enforce watchdogs, sanitize output and finish cleanup. Swift
/// classifies actual desktop records; discovery retains its producer marker.
/// Only the positive contract assertion belongs inside each strict issue scope.
enum AuthModesKnownIssues {
    enum InvalidObservation: Error {
        case commandFailed
        case unexpectedMarkers
        case unexpectedDesktopResult
        case mixedDesktopResults
    }

    struct DesktopResult: Sendable {
        let model: String
        let exit: Int
        let stdout: String
        let stderr: String
    }

    struct Record: Decodable {
        let computer: String?
        let command: [String]?
        let desktopRoute: String?
        let exit: Int?
        let stdout: String?
        let stderr: String?
    }

    static func records(commandSucceeded: Bool, stdout: String, stderr: String) throws -> [Record] {
        guard commandSucceeded && stderr.isEmpty else { throw InvalidObservation.commandFailed }
        return try stdout.split(separator: "\n").map {
            try JSONDecoder().decode(Record.self, from: Data($0.utf8))
        }
    }

    static func desktopResults(_ records: [Record]) throws -> ([DesktopResult], String) {
        let identityRecord = try #require(
            records.first {
                $0.computer == "desktop-installer" && $0.command == ["auth", "local-key", "show"]
            }
        )
        try #require(identityRecord.exit == 0 && identityRecord.stderr == "")
        let identity = try JSONDecoder().decode(
            AuthModesDirectCLI.PublicIdentity.self,
            from: Data(#require(identityRecord.stdout).utf8)
        )
        let results = try records.filter { $0.desktopRoute != nil }.map { record in
            DesktopResult(
                model: try #require(record.desktopRoute),
                exit: try #require(record.exit),
                stdout: try #require(record.stdout),
                stderr: try #require(record.stderr)
            )
        }
        return (results, identity.fingerprint)
    }

    private static func isSingleLine(_ text: String) -> Bool {
        let line = text.last?.isNewline == true ? text.dropLast() : text[...]
        return !line.isEmpty && !line.contains(where: \.isNewline)
    }

    static func desktopClosePassed(_ results: [DesktopResult], fingerprint: String) throws -> Bool {
        guard results.map(\.model) == ["linux-desktop", "headless-mac"] else {
            throw InvalidObservation.unexpectedDesktopResult
        }
        let seed =
            "The device will start Closed; its owner is this computer's local key \(fingerprint).\n"
        let passed = try results.map { result in
            let label = result.model == "linux-desktop" ? "Linux machine" : "Mac"
            let refusal =
                "✗ --close is not supported for \(label) installs: they write no config partition; install without --close, then run 'wendy device access close'\n"
            if result.exit == 2 && ["", seed].contains(result.stdout)
                && result.stderr == refusal
            {
                return true
            }
            guard result.exit == 1,
                result.stdout == seed + "Fetching available devices...\n",
                result.stderr.hasPrefix(
                    "✗ device type \"\(result.model)\" not found in manifest; available: "
                ),
                isSingleLine(result.stderr),
                !result.stderr.lowercased().contains("warning"),
                !result.stderr.lowercased().contains("could not fetch")
            else { throw InvalidObservation.unexpectedDesktopResult }
            return false
        }
        guard passed[0] == passed[1] else { throw InvalidObservation.mixedDesktopResults }
        return passed[0]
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

    static func desktopClose(_ results: [DesktopResult], fingerprint: String) throws {
        let passed = try desktopClosePassed(results, fingerprint: fingerprint)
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
