import Foundation
import Testing
import WendyE2ETesting

@Suite
struct `'wendy data download'` {
    /**
     Downloads a sealed telemetry episode into a new directory. The published
     manifest matches inspect and every local payload has its declared size
     and SHA-256. Repeating the command preserves the completed copy. When
     staging contains only a prefix of the telemetry payload, downloading to
     that destination finishes it and publishes the same verified files.
     */
    @Test(.enabled(if: TelemetryEpisodeFixture.available, "Requires a private managed Linux Agent on loopback"))
    func `downloads a telemetry episode and resumes a partial transfer`() async throws {
        let fixture = TelemetryEpisodeFixture()
        try await fixture.run { cli, episode in
            // Stop only after the real 1 Hz Linux sampler has produced a row.
            try await cli.sh("""
                sample="$WENDY_E2E_RUN_DIR/managed-agent/config/episodes/\(episode.id).partial/telemetry.jsonl"
                for i in $(seq 1 100); do test ! -s "$sample" || break; sleep 0.1; done
                test -s "$sample"
                """)
            try await fixture.stop(cli, episode)
            let enter = "cd \(fixture.name) && "
            try await fixture.inspect(cli, episode: episode)
            try await fixture.download(cli, episode: episode, to: "complete")
            // Replace the shell so the session observes the CLI's own exit or signal.
            try await cli.sh(enter + "exec " + fixture.command("download \(episode.id) --output complete")) { result in
                try #require(TelemetryEpisodeFixture.acceptsCompletedDownloadRepeat(result))
            }

            try await cli.sh("""
                set -eu
                cd \(fixture.name)
                mkdir resumed.partial
                head -c 8 complete/telemetry.jsonl > resumed.partial/telemetry.jsonl
                test "$(wc -c < resumed.partial/telemetry.jsonl)" -lt "$(wc -c < complete/telemetry.jsonl)"
                test ! -e resumed
                """)
            try await fixture.download(cli, episode: episode, to: "resumed")
            try await cli.sh(enter + "test ! -e resumed.partial && diff -r complete resumed")
        }
    }
}
