import Foundation
import Testing

/// Launch fixtures enforce watchdogs, sanitize output and finish cleanup. Swift
/// classifies actual desktop records.
/// Only the positive contract assertion belongs inside each strict issue scope.
enum AuthModesKnownIssues {
    enum InvalidObservation: Error {
        case unexpectedDesktopResult
        case mixedDesktopResults
    }

    struct DesktopResult: Sendable {
        let model: String
        let exit: Int
        let stdout: String
        let stderr: String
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

    static func desktopClose(_ results: [DesktopResult], fingerprint: String) throws {
        let passed = try desktopClosePassed(results, fingerprint: fingerprint)
        withKnownIssue(
            "[WDY-4446 — wendy install rejects the documented Linux Desktop and Headless Mac targets](https://linear.app/wendylabsinc/issue/WDY-4446/wendy-install-rejects-the-documented-linux-desktop-and-headless-mac)"
        ) {
            #expect(passed)
        }
    }

}
