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
struct `'wendy app create'` {
    /** Without a terminal, missing name refuses before authentication. */
    @Test
    func `requires a name for scripted app creation`() async throws {
        try await refuseCreateInput(
            "--app sh.wendy.e2e.missing --yes",
            guidance: "No name given. Add --name <name>"
        )
    }

    /** Without a terminal, missing app id refuses before authentication. */
    @Test
    func `requires an app id for scripted app creation`() async throws {
        try await refuseCreateInput(
            "--name Example --yes",
            guidance: "No app id given. Add --app <id>"
        )
    }

    /** Without a terminal, missing confirmation refuses before authentication. */
    @Test
    func `requires confirmation for scripted app creation`() async throws {
        try await refuseCreateInput(
            "--name Example --app sh.wendy.e2e.missing",
            guidance: "Nothing is created without confirming. Add --yes"
        )
    }

    private func refuseCreateInput(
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
            try await cli.sh("wendy app create \(flags) </dev/null") { result in
                #expect(result.status.isFailure)
                #expect(result.stdout.isEmpty)
                #expect(result.readableStderr.contains(guidance))
            }
        }
    }
}
