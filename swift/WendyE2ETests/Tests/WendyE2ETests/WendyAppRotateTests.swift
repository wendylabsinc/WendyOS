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
struct `'wendy app rotate'` {
    /** A key rotation needs a deployment UUID before key lookup. */
    @Test
    func `requires a deployment id for key rotation`() async throws {
        try await refuseRotateInput(
            "",
            guidance: "--deployment must be a deployment id (lower-case UUID)"
        )
    }

    /** A key rotation needs explicit target UUIDs before key lookup. */
    @Test
    func `requires target device ids for key rotation`() async throws {
        try await refuseRotateInput(
            "--deployment 11111111-1111-4111-8111-111111111111",
            guidance: "name each target device with --device <uuid>"
        )
    }

    private func refuseRotateInput(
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
            try await cli.sh("wendy app rotate \(flags) </dev/null") { result in
                #expect(result.status.isFailure)
                #expect(result.stdout.isEmpty)
                #expect(result.readableStderr.contains(guidance))
            }
        }
    }
}
