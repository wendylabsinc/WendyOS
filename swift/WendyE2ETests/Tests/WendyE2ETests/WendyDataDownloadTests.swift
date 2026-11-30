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
            let work = URL(fileURLWithPath: try #require(cli.workingDirectory)).appendingPathComponent(fixture.name)
            let enter = "cd \(fixture.name) && "
            try await cli.sh(fixture.command("inspect \(episode.id)")) { result in
                try result.requireSuccess()
                try Data(result.stdout.utf8).write(to: work.appendingPathComponent("inspected.json"))
            }

            func download(_ destination: String) async throws {
                let args = "download \(episode.id) --output \(destination)"
                try await cli.sh(enter + fixture.command(args)) { result in
                    try result.requireSuccess()
                    try Data(result.stdout.utf8).write(to: work.appendingPathComponent("download.json"))
                }
                try await cli.sh("""
                    cd \(fixture.name) || exit 1
                    python3 - '\(destination)' '\(episode.id)' '\(episode.name)' <<'PY'
                    import hashlib, json, pathlib, sys
                    root = pathlib.Path(sys.argv[1])
                    manifest = json.loads((root / "manifest.json").read_bytes())
                    assert manifest == json.loads(pathlib.Path("inspected.json").read_bytes())
                    assert (manifest["id"], manifest["name"], manifest["state"]) == (*sys.argv[2:], "complete")
                    receipt = json.loads(pathlib.Path("download.json").read_bytes())
                    assert (receipt["episode"], receipt["destination"]) == (manifest["id"], str(root))
                    files = manifest["files"]
                    paths = [f["path"] for f in files] + ["manifest.json"]
                    assert sorted(paths) == sorted(receipt["files"]) == sorted(
                        p.relative_to(root).as_posix() for p in root.rglob("*") if p.is_file())
                    for f in files:
                        data = (root / f["path"]).read_bytes()
                        assert len(data) == f["size"] and hashlib.sha256(data).hexdigest() == f["sha256"], f["path"]
                    assert receipt["bytes"] == sum((root / p).stat().st_size for p in paths)
                    samples = [json.loads(line) for line in (root / "telemetry.jsonl").read_text().splitlines()]
                    source, = manifest["sources"]
                    assert source["source"]["id"] == "telemetry" and source["count"] == len(samples) > 0
                    assert all(s["values"]["memory_total_bytes"] > 0 and s["values"]["uptime_seconds"] >= 0 for s in samples)
                    print(f"{manifest['id']} {len(samples)} telemetry samples; verified {len(files)} payloads")
                    PY
                    """)
            }
            try await download("complete")
            // The CLI currently diagnoses an already-published destination. Preserve its verified contents.
            try await cli.sh(enter + fixture.command("download \(episode.id) --output complete")) { result in
                if result.status.isFailure {
                    try #require(result.readableStderr.contains("destination already exists"))
                }
            }

            try await cli.sh("""
                set -eu
                cd \(fixture.name)
                mkdir resumed.partial
                head -c 8 complete/telemetry.jsonl > resumed.partial/telemetry.jsonl
                test "$(wc -c < resumed.partial/telemetry.jsonl)" -lt "$(wc -c < complete/telemetry.jsonl)"
                test ! -e resumed
                """)
            try await download("resumed")
            try await cli.sh(enter + "test ! -e resumed.partial && diff -r complete resumed")
        }
    }
}
