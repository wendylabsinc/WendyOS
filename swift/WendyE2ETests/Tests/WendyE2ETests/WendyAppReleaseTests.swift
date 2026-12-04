import Foundation
import Testing
import WendyE2ETesting

@Suite(
    .serialized,
    .enabled(
        if: WendyE2EMachine.cli.isLocal && WendyE2EMachine.cli.os != .windows
            && WendyE2EEnvironment.isolation == .perTest,
        "Requires a local POSIX CLI and per-test isolation"
    )
)
struct `'wendy app release'` {
    /** A catalog reference requires an explicit tag before authentication. */
    @Test
    func `requires a tag for a catalog release`() async throws {
        try await refuseReleaseInput(
            "",
            guidance: "a release tag is required (--tag); there is no implicit 'latest'"
        )
    }

    /** A malformed digest cannot fall back to an implicit latest image. */
    @Test
    func `requires a valid digest for a catalog release`() async throws {
        try await refuseReleaseInput(
            "--tag example --digest bad",
            guidance: #"--digest must be sha256:<64 lowercase hex>, got "bad""#
        )
    }

    private func refuseReleaseInput(
        _ flags: String,
        guidance: String,
        filePath: String = #filePath,
        function: String = #function,
        line: Int = #line
    ) async throws {
        try await CLIAndAgentScenario().run(
            authenticated: false,
            filePath: filePath,
            function: function,
            line: line
        ) { cli, _ in
            try await cli.sh("wendy app release \(flags) </dev/null") { result in
                #expect(result.status.isFailure)
                #expect(result.stdout.isEmpty)
                #expect(result.readableStderr.contains(guidance))
            }
        }
    }
}
