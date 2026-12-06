"""Bounded replay of matched sensor evidence through the native Wendy solver.

Default matched360 uses exactly the learned scorers' measured beams, including
their noise/dropout. full1800 is a separate sensor-rich condition, never a fair
same-input head-to-head. This tests single-snapshot global registration and
tracker abstention, not temporal exploration, navigation or physical readiness.
"""
import argparse
import hashlib
import json
import math
from pathlib import Path
import resource
import selectors
import subprocess
import sys
import time

import numpy as np

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from g1_sim.lidar import DIRECTIONS

BEAMS = np.arange(0, len(DIRECTIONS), 5)


def sha(path):
    h = hashlib.sha256()
    with Path(path).open("rb") as f:
        for chunk in iter(lambda: f.read(1024 * 1024), b""):
            h.update(chunk)
    return h.hexdigest()


class Native:
    def __init__(self, binary):
        self.process = subprocess.Popen([str(binary)], stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                        stderr=subprocess.PIPE, text=True, bufsize=1)
        self.selector = selectors.DefaultSelector()
        self.selector.register(self.process.stdout, selectors.EVENT_READ)

    def request(self, value, timeout=8.):
        if self.process.poll() is not None:
            raise RuntimeError("native replay process exited")
        self.process.stdin.write(json.dumps(value, separators=(",", ":"), allow_nan=False) + "\n")
        self.process.stdin.flush()
        if not self.selector.select(timeout):
            raise TimeoutError("native replay exceeded outer deadline")
        raw = self.process.stdout.readline()
        if not raw:
            raise RuntimeError("native replay closed output")
        return json.loads(raw)

    def close(self):
        self.selector.close()
        self.process.stdin.close()
        try:
            self.process.wait(timeout=2)
        except subprocess.TimeoutExpired:
            self.process.kill()
            self.process.wait(timeout=2)
        self.process.stdout.close()
        self.process.stderr.close()


def pose_error(estimate, truth):
    if estimate is None:
        return None, None
    error = float(np.linalg.norm(np.asarray(estimate[:2]) - truth[:2]))
    yaw = abs(math.remainder(float(estimate[2]-truth[2]), 2*math.pi))
    return error, math.degrees(yaw)


def summary(rows):
    count = len(rows)
    estimated = [r for r in rows if r["best_position_error_m"] is not None]
    confident = [r for r in rows if r["native"].get("confident")]
    return {
        "samples": count,
        "best_estimate_coverage": len(estimated) / count if count else None,
        "best_valid_coverage": sum(bool(r["native"].get("best_valid")) for r in rows) / count if count else None,
        "best_success_rate_all_samples": sum(r["best_success"] for r in rows) / count if count else None,
        "native_confident_coverage": len(confident) / count if count else None,
        "native_confident_accuracy": sum(r["confident_success"] for r in confident) / len(confident) if confident else None,
        "native_confident_wrong": sum(not r["confident_success"] for r in confident),
        "error_samples": len(estimated),
        "position_median_m": float(np.median([r["best_position_error_m"] for r in estimated])) if estimated else None,
        "position_p95_m": float(np.quantile([r["best_position_error_m"] for r in estimated], .95)) if estimated else None,
        "heading_median_deg": float(np.median([r["best_heading_error_deg"] for r in estimated])) if estimated else None,
        "heading_p95_deg": float(np.quantile([r["best_heading_error_deg"] for r in estimated], .95)) if estimated else None,
        "elapsed_p50_ms": float(np.median([r["wall_s"]*1000 for r in rows])) if rows else None,
        "elapsed_p95_ms": float(np.quantile([r["wall_s"]*1000 for r in rows], .95)) if rows else None,
        "errors": {message: sum(r["native"].get("error") == message for r in rows)
                   for message in sorted({r["native"]["error"] for r in rows if r["native"].get("error")})},
    }


def evaluate(args):
    root = Path(args.dataset)
    manifest_path = root / "manifest.json"
    manifest = json.loads(manifest_path.read_text())
    split = manifest["splits"][args.split]
    path = root / split["file"]
    if sha(path) != split["sha256"]:
        raise ValueError("dataset checksum mismatch")
    with np.load(path, allow_pickle=False) as archive:
        data = {key: archive[key] for key in archive.files}
    if args.beam_mode == "matched360":
        measured, directions = data["observed"], DIRECTIONS[BEAMS]
    else:
        measured, directions = data["full_ranges"], DIRECTIONS
    if measured.ndim != 2 or measured.shape[1] != len(directions):
        raise ValueError("unexpected sensor beam layout")
    selected = []
    for room in sorted(set(data["room"].tolist())):
        ids = sorted(set(data["base_pose_id"][data["room"] == room].tolist()))[:args.base_poses_per_room]
        selected.extend(np.flatnonzero((data["room"] == room) & np.isin(data["base_pose_id"], ids)).tolist())
    if not selected:
        raise ValueError("empty native evaluation selection")
    binary = Path(args.binary).resolve()
    # This evaluator starts exactly one subprocess. RUSAGE_CHILDREN records its
    # user/system CPU after wait(), separately from Python and elapsed latency.
    cpu_before = resource.getrusage(resource.RUSAGE_CHILDREN)
    worker = Native(binary)
    rows = []
    room_search = {}
    active_room = None
    try:
        for index in selected:
            room = str(data["room"][index])
            if room != active_room:
                info = manifest["rooms"][room]
                geometry_path = root / info["geometry_file"]
                if sha(geometry_path) != info["geometry_sha256"]:
                    raise ValueError("known geometry checksum mismatch")
                bank_path = root / info["bank_file"]
                if sha(bank_path) != info["bank_sha256"]:
                    raise ValueError("known candidate bank checksum mismatch")
                with np.load(bank_path, allow_pickle=False) as archive:
                    bank_poses = archive["poses"]
                if bank_poses.ndim != 2 or bank_poses.shape[1] != 3 or not len(bank_poses) or not np.isfinite(bank_poses).all():
                    raise ValueError("invalid candidate bank poses")
                bounds = {"min": bank_poses[:, :2].min(axis=0).tolist(),
                          "max": bank_poses[:, :2].max(axis=0).tolist()}
                result = worker.request({"geometry": json.loads(geometry_path.read_text()), "search_bounds": bounds})
                if not result.get("ready"):
                    raise RuntimeError(result.get("error", "native map did not initialize"))
                if result.get("search_bounds") != bounds:
                    raise RuntimeError("native adapter did not acknowledge the known search extent")
                room_search[room] = {"bounds_xy_m": bounds, "source": "known bank pose extent; no observation truth used",
                                     "bank_file": info["bank_file"], "bank_sha256": info["bank_sha256"],
                                     "original_geometry_sha256": info["geometry_sha256"]}
                active_room = room
            ranges = measured[index]
            valid = np.isfinite(ranges) & (ranges > 0)
            points = directions[valid] * ranges[valid, None]
            start = time.perf_counter()
            result = worker.request({"id": str(index), "points": points.tolist(), "floor_relative": -1.,
                                     "timeout_ms": args.timeout_ms})
            wall = time.perf_counter()-start
            position, yaw = pose_error(result.get("estimate_best"), data["truth"][index])
            cp, cy = pose_error(result.get("estimate_confident"), data["truth"][index])
            rows.append({"sample_index": index, "room": room, "scenario": str(data["scenario"][index]),
                         "base_pose_id": int(data["base_pose_id"][index]), "valid_points": int(valid.sum()),
                         "simulation_ns": int(data["simulation_ns"][index]), "wall_s": wall, "native": result,
                         "best_position_error_m": position, "best_heading_error_deg": yaw,
                         "best_success": position is not None and position <= .3 and yaw <= 10,
                         "confident_success": cp is not None and cp <= .3 and cy <= 10})
            if len(rows) % 14 == 0:
                print(json.dumps({"completed": len(rows), "selected": len(selected)}), flush=True)
    finally:
        worker.close()
    cpu_after = resource.getrusage(resource.RUSAGE_CHILDREN)
    user_cpu_s = cpu_after.ru_utime-cpu_before.ru_utime
    system_cpu_s = cpu_after.ru_stime-cpu_before.ru_stime
    source_dir = Path(__file__).resolve().parents[3] / "internal/twinrobot/sitenav"
    report = {"schema": "wendy.native-scorer-evaluation.v2", "beam_mode": args.beam_mode,
              "dataset_manifest_sha256": sha(manifest_path), "split": args.split,
              "binary_sha256": sha(binary), "adapter_source_sha256": sha(Path(__file__).parent/"native-scorer/main.go"),
              "native_source_sha256": {p.name: sha(p) for p in sorted(source_dir.glob("*.go")) if not p.name.endswith("_test.go")},
              "timeout_ms": args.timeout_ms, "base_poses_per_room": args.base_poses_per_room,
              "search_support": {"rooms": room_search,
                  "scope": "Native Base search-floor faces clipped to the learned bank XY extent; original wall/object distance maps unchanged",
                  "remaining_difference": "Native searches continuous XY/yaw within the extent; learned scorers rank a finite bank and its top-K proposals"},
              "native_process_cpu": {
                  "measurement": "RUSAGE_CHILDREN user/system delta after waiting for the sole native subprocess",
                  "scope": "Includes process startup, map initialization, all snapshots, JSON I/O and shutdown; excludes Python CPU",
                  "user_s": user_cpu_s, "system_s": system_cpu_s,
                  "total_s": user_cpu_s+system_cpu_s,
                  "amortized_ms_per_snapshot": 1000*(user_cpu_s+system_cpu_s)/len(rows),
                  "snapshots": len(rows)},
              "success_definition": {"position_m": .3, "heading_deg": 10.}, "overall": summary(rows),
              "groups": {f"{room}/{scenario}": summary([r for r in rows if r["room"] == room and r["scenario"] == scenario])
                         for room, scenario in sorted({(r["room"], r["scenario"]) for r in rows})},
              "rows": rows,
              "limitations": ["Independent snapshot global registration with a fresh tracker per sample; no temporal exploration or visual hints.",
                              "Replay freshness is rebased to execution time, not measured original sensor transport freshness.",
                              "Native best fit and native confirmed pose are reported separately; missing estimates count as failed all-sample success.",
                              "Compare learned scores only on these sample indices; this bounded subset is not the whole test set.",
                              "full1800 uses richer clean sensor evidence than the learned scorer and is not a matched-input comparison."]}
    with Path(args.output).open("x") as f:
        json.dump(report, f, indent=2, allow_nan=False)
        f.write("\n")
    print(json.dumps(report["overall"], indent=2))


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--dataset", required=True)
    parser.add_argument("--binary", required=True)
    parser.add_argument("--output", required=True)
    parser.add_argument("--split", default="test")
    parser.add_argument("--base-poses-per-room", type=int, default=8)
    parser.add_argument("--timeout-ms", type=int, default=1000)
    parser.add_argument("--beam-mode", choices=("matched360", "full1800"), default="matched360")
    args = parser.parse_args()
    if not 1 <= args.base_poses_per_room <= 1000 or not 1 <= args.timeout_ms <= 5000:
        parser.error("require 1..1000 base poses and 1..5000 timeout milliseconds")
    evaluate(args)
