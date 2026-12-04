import Foundation
import Testing
import WendyE2ETesting

@Suite(
    .serialized,
    .enabled(if: WendyE2EMachine.cli.os != .windows, "Requires POSIX stdin redirection")
)
struct `'wendy app release'` {
    /** A catalog reference requires an explicit tag before authentication. */
    @Test
    func `requires a tag for a catalog release`() async throws {
        try await refuseReleaseInput("", guidance: "--tag")
    }

    /** A malformed digest cannot fall back to an implicit latest image. */
    @Test
    func `requires a valid digest for a catalog release`() async throws {
        try await refuseReleaseInput("--tag example --digest bad", guidance: "--digest")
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
                #expect(result.readableStderr.contains(guidance))
            }
        }
    }
}
