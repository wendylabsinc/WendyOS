import Foundation
import Testing

/// Controlled classification/file inputs only; these tests do not establish a CLI or LAN run.
@Suite
struct AuthModesDirectCLIBoundaryTests {
    private let fingerprint = "sha256:fixture"

    private func result(
        _ model: String,
        known: Bool,
        announcement: Bool = false
    ) -> AuthModesKnownIssues.DesktopResult {
        let seed =
            "The device will start Closed; its owner is this computer's local key \(fingerprint).\n"
        let label = model == "linux-desktop" ? "Linux machine" : "Mac"
        return .init(
            model: model,
            exit: known ? 1 : 2,
            stdout: known ? seed + "Fetching available devices...\n" : (announcement ? seed : ""),
            stderr: known
                ? "✗ device type \"\(model)\" not found in manifest; available: fixture\n"
                : "✗ --close is not supported for \(label) installs: they write no config partition; install without --close, then run 'wendy device access close'\n"
        )
    }

    @Test(arguments: [false, true])
    func `distinguishes known and correct desktop results`(known: Bool) throws {
        let observations = [
            result("linux-desktop", known: known), result("headless-mac", known: known),
        ]
        #expect(
            try AuthModesKnownIssues.desktopClosePassed(observations, fingerprint: fingerprint)
                == !known
        )
    }

    @Test
    func `public JSON fields reject trailing commas before decoding`() throws {
        for malformed in [
            #"{"fingerprint":"public",}"#, "[{},]", #"{"keys":[{},],"shape":"closed"}"#,
        ] {
            #expect(throws: (any Error).self) { try AuthModesJSON.object(malformed) }
        }
        let valid = #"{"literal":",]","escaped":"\"}"}"#
        #expect(try AuthModesJSON.object(valid) is [String: Any])
    }

    @Test
    func `accepts only a clean optional owner announcement on correct refusal`() throws {
        let observations = [
            result("linux-desktop", known: false, announcement: true),
            result("headless-mac", known: false),
        ]
        #expect(try AuthModesKnownIssues.desktopClosePassed(observations, fingerprint: fingerprint))
    }

    @Test(arguments: [false, true])
    func `rejects mixed alias outcomes in both orders`(firstKnown: Bool) {
        let observations = [
            result("linux-desktop", known: firstKnown), result("headless-mac", known: !firstKnown),
        ]
        #expect(throws: AuthModesKnownIssues.InvalidObservation.self) {
            try AuthModesKnownIssues.desktopClosePassed(observations, fingerprint: fingerprint)
        }
    }

    @Test(arguments: [false, true])
    func `unrelated stderr and unexpected exits remain ordinary errors`(known: Bool) {
        let original = result("linux-desktop", known: known)
        for changed in [
            AuthModesKnownIssues.DesktopResult(
                model: original.model,
                exit: original.exit,
                stdout: original.stdout,
                stderr: original.stderr + "warning: catalog unavailable\n"
            ),
            AuthModesKnownIssues.DesktopResult(
                model: original.model,
                exit: original.exit,
                stdout: original.stdout,
                stderr: original.stderr + "\n"
            ),
            AuthModesKnownIssues.DesktopResult(
                model: original.model,
                exit: original.exit,
                stdout: original.stdout,
                stderr: original.stderr + "\u{0085}"
            ),
            AuthModesKnownIssues.DesktopResult(
                model: original.model,
                exit: -15,
                stdout: original.stdout,
                stderr: original.stderr
            ),
            AuthModesKnownIssues.DesktopResult(
                model: original.model,
                exit: 0,
                stdout: original.stdout,
                stderr: original.stderr
            ),
            AuthModesKnownIssues.DesktopResult(
                model: original.model,
                exit: original.exit,
                stdout: original.stdout + "Fetching available devices...\n",
                stderr: original.stderr
            ),
        ] {
            #expect(throws: AuthModesKnownIssues.InvalidObservation.self) {
                try AuthModesKnownIssues.desktopClosePassed(
                    [changed, result("headless-mac", known: known)],
                    fingerprint: fingerprint
                )
            }
        }
    }

    @Test
    func `missing duplicated or mismatched identity observations are not known defects`() {
        let first = result("linux-desktop", known: true)
        for observations in [
            [], [first], [first, first], [first, result("headless-mac", known: true), first],
        ] {
            #expect(throws: AuthModesKnownIssues.InvalidObservation.self) {
                try AuthModesKnownIssues.desktopClosePassed(observations, fingerprint: fingerprint)
            }
        }
        #expect(throws: AuthModesKnownIssues.InvalidObservation.self) {
            try AuthModesKnownIssues.desktopClosePassed(
                [first, result("headless-mac", known: true)],
                fingerprint: "different"
            )
        }
    }

    @Test
    func `private output is rejected without including it in the error`() throws {
        let publicOutput = Data("public fingerprint".utf8)
        try AuthModesDirectCLI.requirePublic(publicOutput, Data())
        let inert = Data(
            "-----BEGIN PRIVATE KEY-----\ninert unit input\n-----END PRIVATE KEY-----".utf8
        )
        for (out, err) in [(inert, Data()), (Data(), inert)] {
            #expect(throws: AuthModesDirectCLI.ObservationError.self) {
                try AuthModesDirectCLI.requirePublic(out, err)
            }
        }
    }

    @Test
    func `identity change diagnostics do not contain the compared bytes`() throws {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent(
            UUID().uuidString
        )
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: false)
        defer {
            do { try FileManager.default.removeItem(at: directory) } catch {
                Issue.record(error, "Could not remove the inert boundary fixture")
            }
        }
        let path = directory.appendingPathComponent("inert-identity")
        let before = Data("inert original bytes".utf8)
        try before.write(to: path)
        try AuthModesDirectCLI.requireUnchanged(before, at: path.path)
        try Data("inert replacement bytes".utf8).write(to: path)
        #expect(throws: AuthModesDirectCLI.ObservationError.self) {
            try AuthModesDirectCLI.requireUnchanged(before, at: path.path)
        }
    }
}
