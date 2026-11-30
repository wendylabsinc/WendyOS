import Testing
import WendyE2ETesting

@Suite
struct `telemetry episode fixture guards` {
    /**
     A repeat download may succeed or report that the completed destination exists.
     A signal or another failure must fail the check, even after the expected diagnostic.
     */
    @Test(.enabled(if: WendyE2EMachine.current.os != .windows, "Exercises POSIX signal termination"))
    func `requires a normal exit when repeating a completed download`() async throws {
        try await WendyE2ESession.with(.current) { cli in
            let diagnostic = "echo destination already exists >&2"
            for (script, code, accepted): (String, Int?, Bool) in [
                ("exit 0", 0, true),
                ("\(diagnostic); exit 1", 1, true),
                ("echo unrelated >&2; exit 1", 1, false),
                ("\(diagnostic); exit 2", 2, false),
                ("\(diagnostic); exit 143", 143, false),
                ("\(diagnostic); kill -TERM $$", nil, false),
            ] {
                try await cli.sh("cd . && exec /bin/sh -c '\(script)'") { result in
                    #expect(result.status.exitCode == code)
                    if code == nil {
                        #expect(result.readableStderr.contains("destination already exists"))
                    }
                    #expect(TelemetryEpisodeFixture.acceptsCompletedDownloadRepeat(result) == accepted)
                }
            }
        }
    }
}
