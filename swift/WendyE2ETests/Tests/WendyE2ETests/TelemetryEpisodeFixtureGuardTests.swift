import Testing
import WendyE2ETesting

@Suite
struct `telemetry episode fixture guards` {
    @Test
    func `checks the configured drain against capture stop and seal timestamps`() {
        let capture: Int64 = 10_200_000_000
        for (duration, accepted): (Int64, Bool) in [
            (-1, false), (14_999_999_999, false), (15_000_000_000, true),
            (17_000_000_000, true), (17_000_000_001, false), (30_000_000_000, false),
        ] {
            #expect(TelemetryEpisodeFixture.acceptsDrain(captureStop: capture, sealed: capture + duration,
                                                        configuredSeconds: 15) == accepted)
        }
    }

    /**
     The ten-second campaign capture can finish up to two seconds late.
     The longer deadline for observing a sealed episode is independent.
     */
    @Test
    func `bounds the campaign capture stop independently of sealing`() {
        for (nanos, accepted): (Int64, Bool) in [
            (9_000_000_000, false),
            (9_999_999_999, false),
            (10_000_000_000, true),
            (11_000_000_000, true),
            (12_000_000_000, true),
            (12_000_000_001, false),
            (30_000_000_000, false),
        ] {
            #expect(TelemetryEpisodeFixture.acceptsCampaignCaptureStop(nanos) == accepted)
        }
    }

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
