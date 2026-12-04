import Foundation
import Testing
import WendyE2ETesting

@Suite(
    .serialized,
    .enabled(if: WendyE2EMachine.cli.os != .windows, "Requires POSIX stdin redirection")
)
struct `'wendy app deployment show'` {

    /**
     A bare deployment name is insufficient. The CLI requests the exact
     app/name pair; fuzzy matching is an open idea rather than a requirement.
     */
    @Test
    func `requires an exact app and deployment pair`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            try await cli.sh("wendy app deployment show workshop </dev/null") { result in
                #expect(result.status.isFailure)
                #expect(result.readableStderr.contains("<app>/<name>"))
            }
        }
    }
}
