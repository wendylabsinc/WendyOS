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
        try await cli.sh("""
            cd \(name) || exit 1
            python3 - '\(destination)' '\(episode.id)' '\(episode.name)' '\(includesApplicationRecords ? "campaign" : "manual")' <<'PY'
            import hashlib, json, pathlib, sys
            root = pathlib.Path(sys.argv[1])
            manifest = json.loads((root / "manifest.json").read_bytes())
            assert manifest == json.loads(pathlib.Path("inspected.json").read_bytes())
            assert (manifest["id"], manifest["name"], manifest["state"]) == (sys.argv[2], sys.argv[3], "complete")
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
            sources = manifest["sources"]
            expected = ["applications", "telemetry"] if sys.argv[4] == "campaign" else ["telemetry"]
            assert sorted(s["source"]["id"] for s in sources) == expected
            source, = [s for s in sources if s["source"]["id"] == "telemetry"]
            assert source["count"] == len(samples) > 0
            assert all(s["values"]["memory_total_bytes"] > 0 and s["values"]["uptime_seconds"] >= 0 for s in samples)
            if sys.argv[4] == "campaign":
                timestamps = [s["episode_nanos"] for s in samples]
                assert len(timestamps) >= 2 and timestamps == sorted(set(timestamps))
            print(f"{manifest['id']} {len(samples)} telemetry samples; verified {len(files)} payloads")
            PY
            """)
    }
}
