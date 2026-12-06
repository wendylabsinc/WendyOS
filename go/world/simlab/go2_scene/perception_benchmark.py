"""Compare moving-camera geometry with frozen detector masks and separately recorded truth."""
import argparse
import json
import math
import sqlite3
import tempfile
from collections import defaultdict
from contextlib import closing
from pathlib import Path

import numpy as np

from .memory_correction import correct_poses
from .perception_comparison import replay_trials
from .perception_score import score_trial
from .spatial_memory import replay


def p95(values):
    return float(np.percentile(values, 95)) if values else None


def summarize(sightings, reference):
    matched = [s for s in sightings if s["matched"]]
    placed = [s for s in matched if "position_m" in s]
    by_target = defaultdict(set)
    by_id = defaultdict(set)
    for s in matched:
        if s["object_id"] is not None:
            by_target[s["target"]].add(s["object_id"])
            by_id[s["object_id"]].add(s["target"])
    deltas = []
    for s in placed:
        exact = reference.get((s["frame"], s["target"]))
        if exact is not None:
            deltas.append(math.dist(s["position_m"], exact))
    return {
        "visible": len(sightings), "matched_masks": len(matched), "placed": len(placed),
        "placed_fraction_of_matches": len(placed) / len(matched) if matched else None,
        "with_id": sum(s["object_id"] is not None for s in matched),
        "wrong_merges": {k: sorted(v) for k, v in by_id.items() if len(v) > 1},
        "split_ids": {k: sorted(v) for k, v in by_target.items() if len(v) > 1},
        "paired_3d_samples": len(deltas), "p95_delta_from_exact_dense_m": p95(deltas),
        "p95_distance_to_target_surface_m": p95([s["distance_to_surface_m"] for s in placed]),
    }


def revisit_identity(rows, target):
    chosen = [s for s in rows if s["target"] == target]
    def phase_ids(phase):
        return sorted({s["object_id"] for s in chosen if s["phase"] == phase and s.get("object_id")})
    before, after = phase_ids("before"), phase_ids("after")
    return {"before_ids": before, "after_ids": after, "same_id": len(before) == 1 and before == after}


def verify_image_evidence(baseline, replays, dropout):
    evidence = [(f["id"], f["rgb_sha256"], [(o["bbox_xyxy"], o["score"], o["label"], o.get("mask_sha256"))
                                             for o in f["observations"]]) for f in baseline["frames"]]
    withheld = retained = 0
    for mode, result in replays.items():
        if len(result["frames"]) != len(evidence):
            raise ValueError("replay lost a capture frame")
        for (fid, rgb, obs), frame in zip(evidence, result["frames"], strict=True):
            if (frame["id"], frame["rgb_sha256"], len(frame["observations"])) != (fid, rgb, len(obs)):
                raise ValueError("replay changed image evidence")
            for (box, score, label, digest), replayed in zip(obs, frame["observations"], strict=True):
                if (box, score, label) != (replayed["bbox_xyxy"], replayed["score"], replayed["label"]):
                    raise ValueError("replay changed detector output")
                if digest is not None and digest != replayed.get("mask_sha256"):
                    raise ValueError("replay changed a detector mask")
            if (dropout and mode != "exact_dense" and frame["camera"] == "go2_front"
                    and dropout[0] < frame["time_s"] < dropout[1]):
                if frame["world_from_camera"] is not None or any(o["position_m"] is not None
                                                               for o in frame["observations"]):
                    raise ValueError("pose dropout unexpectedly produced a world position")
                if mode == "estimated_lidar":
                    withheld += 1
                    retained += len(obs)
    return {"robot_frames_without_pose": withheld, "retained_detections": retained}


def room_sightings(database):
    with closing(sqlite3.connect(database)) as db:
        return {(frame, order): (identity, json.loads(obs)["position_m"])
                for frame, order, identity, obs in db.execute(
                    "SELECT frame,ordinal,object_id,observation FROM sightings ORDER BY frame,ordinal")}


def check_localization_revision(capture, trial, database, revised, scores):
    """Commit the measured localization update and check the original sighting rows."""
    sources = json.loads((capture / "frames.json").read_text())["frames"]
    frames = json.loads((trial / "observations.json").read_text())["frames"]
    replay(capture, trial, database)
    with closing(sqlite3.connect(database)) as db:
        room, epoch = db.execute("SELECT room_id,epoch FROM room").fetchone()
    before = room_sightings(database)
    changes = dict(room_id=room, epoch=epoch, revision=1, poses=revised)
    correct_poses(database, **changes)
    after = room_sightings(database)
    if before.keys() != after.keys():
        raise AssertionError("localization revision changed the evidence rows")
    original = {f["id"]: np.array(f["world_from_camera"]) for f in frames if f["world_from_camera"] is not None}
    movement = []
    errors = []
    changed_ids = []
    for (fid, ordinal), (prior_id, point) in before.items():
        new_id, new_point = after[(fid, ordinal)]
        if new_id != prior_id:
            changed_ids.append([fid, ordinal, prior_id, new_id])
        if point is not None and fid in revised:
            optical = np.linalg.solve(original[fid], [*point, 1])
            expected = np.array(revised[fid]) @ optical
            errors.append(math.dist(expected[:3], new_point))
            movement.append(math.dist(point, new_point))

    # Scoring starts here. The sensor-only mapper never receives this reference trajectory.
    errors_before, errors_after = [], []
    for f in sources:
        fid = f["id"]
        if fid in revised:
            reference = np.array(f["world_from_camera"])[:3, 3]
            errors_before.append(math.dist(reference, original[fid][:3, 3]))
            errors_after.append(math.dist(reference, np.array(revised[fid])[:3, 3]))
    surface_before, surface_after = [], []
    targets = {o["name"]: o for o in json.loads((capture / "truth/objects.json").read_text())["objects"]}
    scenario_file = capture / "truth/scenario.json"
    states = json.loads(scenario_file.read_text())["frames"] if scenario_file.is_file() else {}
    for sighting in scores["sightings"]:
        fid = sighting["frame"]
        if fid not in revised or "position_m" not in sighting:
            continue
        target = targets[sighting["target"]]
        center = states.get(fid, {}).get("centers_world_m", {}).get(sighting["target"], target["center_world_m"])
        point = np.array(revised[fid]) @ np.linalg.solve(original[fid], [*sighting["position_m"], 1])
        delta = np.abs(point[:3] - center) - target["half_extents_m"]
        surface_before.append(sighting["distance_to_surface_m"])
        surface_after.append(abs(float(np.linalg.norm(np.maximum(delta, 0)) + min(max(delta), 0))))
    receipt = {
        "evidence_rows": len(before), "revised_placed_rows": len(errors),
        "previously_assigned_rows": sum(v[0] is not None for v in before.values()),
        "changed_identity_rows": changed_ids, "p95_sighting_displacement_m": p95(movement),
        "max_revision_application_error_m": max(errors, default=None),
        "camera_origin_error_p95_m": {"before": p95(errors_before), "after": p95(errors_after)},
        "matched_surface_error_p95_m": {"before": p95(surface_before), "after": p95(surface_after),
                                        "pairs": len(surface_before)},
        "retry_applied": correct_poses(database, **changes),
    }
    receipt["passed"] = bool(receipt["previously_assigned_rows"] and errors and max(errors) < 1e-6
                             and not changed_ids and not receipt["retry_applied"])
    return receipt


def _evaluate(capture, baseline, output, clock_offset_s, dropout):
    capture, baseline, output = map(Path, (capture, baseline, output))
    manifest = json.loads((capture / "frames.json").read_text())
    robot_ids = {f["id"] for f in manifest["frames"] if f["camera"] == "go2_front"}
    scenario_path = capture / "truth/scenario.json"
    scenario = json.loads(scenario_path.read_text()) if scenario_path.is_file() else {}
    original = json.loads((baseline / "observations.json").read_text())
    runs = {"nominal": {}, "clock_skew": {"clock_offset_s": clock_offset_s},
            "pose_dropout": {"pose_dropout": dropout}}
    summary = {"clock_offset_s": clock_offset_s, "pose_dropout_s": list(dropout),
               "scenario": scenario.get("scenario"), "runs": {}}
    for name, faults in runs.items():
        directory = output / name
        replays = replay_trials(capture, baseline, directory, **faults)
        evidence = verify_image_evidence(original, replays, faults.get("pose_dropout"))
        if name == "pose_dropout":
            if not evidence["robot_frames_without_pose"]:
                raise ValueError("select a dropout interval spanning a Go2 exposure and the odometry gap limit")
            summary["dropout_evidence"] = evidence
        modes = {}
        reference = {}
        for mode in ("exact_dense", "estimated_dense", "estimated_lidar"):
            trial = directory / mode
            result = score_trial(trial)
            (trial / "score.json").write_text(json.dumps(result, indent=2) + "\n")
            robot = [s for s in result["sightings"] if s["frame"] in robot_ids]
            if mode == "exact_dense":
                reference = {(s["frame"], s["target"]): s["position_m"] for s in robot if "position_m" in s}
            stats = {"robot": summarize(robot, reference)}
            if scenario:
                shelf = [s for s in robot if s["target"] in scenario["stable_targets"]]
                stats["stable_shelves"] = summarize(shelf, reference)
                stats["revisit_identity"] = {target: revisit_identity(shelf, target)
                                             for target in scenario["stable_targets"]}
                stats["turning_shelves"] = summarize(
                    [s for s in shelf if s["phase"] in ("turn_away", "return")], reference)
                moved = scenario.get("relocated_target")
                if moved:
                    rows = [s for s in robot if s["target"] == moved]
                    stats["relocation_identity"] = revisit_identity(rows, moved)
                    stats["relocated_target"] = {phase: summarize([s for s in rows if s["phase"] == phase], reference)
                                                 for phase in ("before", "hidden", "after")}
            modes[mode] = stats
        summary["runs"][name] = modes
    from .perception_localization import revise_camera_poses

    nominal = output / "nominal"
    frames = json.loads((nominal / "estimated_dense/observations.json").read_text())["frames"]
    revised, summary["localization"] = revise_camera_poses(capture / manifest["sensors"], frames)
    (output / "revised_poses.json").write_text(json.dumps(revised, indent=2, allow_nan=False) + "\n")
    summary["localization_revision"] = {}
    for mode in ("estimated_dense", "estimated_lidar"):
        trial = nominal / mode
        scores = json.loads((trial / "score.json").read_text())
        summary["localization_revision"][mode] = check_localization_revision(
            capture, trial, output / (mode + ".sqlite"), revised, scores)
    (output / "summary.json").write_text(json.dumps(summary, indent=2, allow_nan=False) + "\n")
    return summary


def evaluate(capture, baseline, output, clock_offset_s, dropout):
    output = Path(output)
    if output.exists():
        raise FileExistsError(f"choose a new output directory: {output}")
    output.parent.mkdir(parents=True, exist_ok=True)
    # A sibling staging directory preserves relative capture links after the rename.
    with tempfile.TemporaryDirectory(prefix=".perception-benchmark-", dir=output.parent) as tmp:
        summary = _evaluate(capture, baseline, Path(tmp), clock_offset_s, dropout)
        Path(tmp).rename(output)
    return summary


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--capture", required=True, type=Path)
    parser.add_argument("--baseline", required=True, type=Path, help="completed inference trial on this capture")
    parser.add_argument("--out", required=True, type=Path, help="new comparison directory")
    parser.add_argument("--clock-offset-s", type=float, default=0.05)
    parser.add_argument("--pose-dropout", type=float, nargs=2, metavar=("START", "END"), required=True)
    args = parser.parse_args()
    summary = evaluate(args.capture, args.baseline, args.out, args.clock_offset_s, args.pose_dropout)
    print(args.out / "summary.json")
    if not all(row["passed"] for row in summary["localization_revision"].values()):
        parser.exit(1, "localization revision did not preserve identities and evidence\n")


if __name__ == "__main__":
    main()
