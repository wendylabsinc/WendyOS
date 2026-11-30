import Foundation
import Testing
import WendyE2ETesting

extension TelemetryEpisodeFixture {
    @discardableResult
    func inspect(_ cli: WendyE2ESession, episode: Episode) async throws -> Data {
        let work = URL(fileURLWithPath: try #require(cli.workingDirectory)).appendingPathComponent(name)
        return try await cli.sh(command("inspect \(episode.id)")) { result in
            try result.requireSuccess()
            let contents = Data(result.stdout.utf8)
            try contents.write(to: work.appendingPathComponent("inspected.json"))
            return contents
        }
    }

    func download(
        _ cli: WendyE2ESession, episode: Episode, to destination: String, includesApplicationRecords: Bool = false
    ) async throws {
        let work = URL(fileURLWithPath: try #require(cli.workingDirectory)).appendingPathComponent(name)
        let args = "download \(episode.id) --output \(destination)"
        try await cli.sh("cd \(name) && " + command(args)) { result in
            try result.requireSuccess()
            try Data(result.stdout.utf8).write(to: work.appendingPathComponent("download.json"))
        }
        let verifier = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
            .deletingLastPathComponent().deletingLastPathComponent().appendingPathComponent("Support/episode_download.py")
        let arguments = [verifier.path, destination, episode.id, episode.name].map(LocalCLIAssertions.quote)
        try await cli.sh("cd \(name) && python3 -BI " + arguments.joined(separator: " "))
        try await cli.sh("""
            cd \(name) || exit 1
            python3 -BI - '\(destination)' '\(includesApplicationRecords ? "campaign" : "manual")' <<'PY'
            import json, pathlib, sys
            root = pathlib.Path(sys.argv[1])
            manifest = json.loads((root / "manifest.json").read_bytes())
            samples = [json.loads(line) for line in (root / "telemetry.jsonl").read_text().splitlines()]
            sources = manifest["sources"]
            expected = ["applications", "telemetry"] if sys.argv[2] == "campaign" else ["telemetry"]
            assert sorted(s["source"]["id"] for s in sources) == expected
            source, = [s for s in sources if s["source"]["id"] == "telemetry"]
            assert source["count"] == len(samples) > 0
            assert all(s["values"]["memory_total_bytes"] > 0 and s["values"]["uptime_seconds"] >= 0 for s in samples)
            if sys.argv[2] == "campaign":
                timestamps = [s["episode_nanos"] for s in samples]
                assert len(timestamps) >= 2 and timestamps == sorted(set(timestamps))
            print(f"{manifest['id']} {len(samples)} telemetry samples; verified {len(manifest['files'])} payloads")
            PY
            """)
    }
}
