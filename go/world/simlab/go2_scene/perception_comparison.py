"""Replay one saved set of RGB predictions under three pose and range configurations."""

import argparse
import hashlib
import io
import json
import math
import os
import shutil
import tempfile
from pathlib import Path

import numpy as np
from PIL import Image

from .perception_geometry import SensorGeometry
from .perception_observations import Frame, ObjectMap, observe
from .perception_trial import read_media


MODES = ("exact_dense", "estimated_dense", "estimated_lidar")
SCHEMA = "wendy.simlab.go2-perception-sensors.v1"


def _saved_predictions(baseline, frame, work, index, intrinsics):
    predictions = []
    for j, obs in enumerate(frame["observations"]):
        evidence = {}
        mask = None
        if obs.get("mask"):
            original = baseline / obs["mask"]
            data = original.read_bytes()
            with Image.open(io.BytesIO(data)) as image:
                mask = np.array(image, dtype=bool)
            if mask.shape != (intrinsics["height"], intrinsics["width"]):
                raise ValueError(f"mask resolution differs from camera for {frame['id']}")
            evidence = {"mask": f"masks/{index:04d}-{j:03d}.png", "mask_sha256": hashlib.sha256(data).hexdigest()}
            if obs.get("mask_sha256", evidence["mask_sha256"]) != evidence["mask_sha256"]:
                raise ValueError(f"saved mask changed for {frame['id']}")
            first = work / MODES[0] / evidence["mask"]
            first.write_bytes(data)
            for mode in MODES[1:]:
                try:
                    os.link(first, work / mode / evidence["mask"])
                except OSError:
                    shutil.copyfile(first, work / mode / evidence["mask"])
        # Deliberately discard all old poses, positions, support and object IDs.
        predictions.append((obs["label"], obs["score"], obs["bbox_xyxy"], mask, evidence))
    return predictions


def _place(frame, predictions, sparse, min_points):
    observations = []
    for label, score, box, mask, evidence in predictions:
        obs = observe(frame, label, score, box, mask, sparse=sparse, min_lidar_points=min_points)
        obs.update(evidence)
        observations.append(obs)
    return observations


def _frame_geometry(mode, source, sensors, clock_offset_s, dense):
    mobile = source["camera"] == "go2_front"
    t = source["time_s"]
    if mode == "exact_dense":
        pose = source.get("world_from_camera")
        pose_source = "simulator_at_exposure"
    else:
        t += clock_offset_s if mobile else 0
        pose = sensors.camera_at(source["camera"], t)
        pose_source = "interpolated_odometry" if mobile else "surveyed_fixed"
    info = {"pose_time_s": t, "world_from_camera": None if pose is None else np.asarray(pose).tolist(),
            "pose_status": "resolved" if pose is not None else "unavailable", "pose_source": pose_source}
    if mode == "estimated_lidar":
        depth, diagnostic = sensors.lidar_depth(t, pose, source["intrinsics"])
        info.update(range_source="projected_robot_lidar", **diagnostic)
    else:
        depth = dense
        info.update(range_source="simulated_dense_optical_z", range_status="available" if depth is not None else "missing")
    frame = Frame(source["camera"], source["time_s"], source["rgb"], source["intrinsics"], pose, depth)
    return frame, info


def replay_trials(capture, baseline_trial, output, *, clock_offset_s=0.0, pose_dropout=None,
                  min_lidar_points=5, max_pose_gap_s=0.25, max_scan_age_s=0.2):
    """Write scoreable trials using saved image detections. Clock offset simulates a residual RGB timing error."""
    capture, baseline, output = (Path(path).resolve() for path in (capture, baseline_trial, output))
    if not math.isfinite(clock_offset_s) or not isinstance(min_lidar_points, int) or min_lidar_points < 5:
        raise ValueError("clock offset must be finite and minimum LiDAR support at least 5")
    if output.exists():
        raise FileExistsError(f"choose a new comparison directory: {output}")
    manifest_bytes = (capture / "frames.json").read_bytes()
    manifest_sha = hashlib.sha256(manifest_bytes).hexdigest()
    manifest = json.loads(manifest_bytes)
    if manifest.get("version") != 1 or manifest.get("sensors_schema") != SCHEMA:
        raise ValueError("expected a Go2 capture with the perception sensor archive")
    sensor_path = capture / manifest["sensors"]
    with sensor_path.open("rb") as handle:
        if hashlib.file_digest(handle, "sha256").hexdigest() != manifest["sensors_sha256"]:
            raise ValueError("sensor archive differs from capture manifest")
    with np.load(sensor_path, allow_pickle=False) as archive:
        if archive["schema"].item() != SCHEMA:
            raise ValueError("unrecognized sensor archive schema")
        sensors = SensorGeometry(archive, max_scan_age_s=max_scan_age_s, max_pose_gap_s=max_pose_gap_s,
                                 pose_dropout=pose_dropout)
    saved_bytes = (baseline / "observations.json").read_bytes()
    saved = json.loads(saved_bytes)
    if saved.get("schema") != "wendy.simlab.perception.v1" or saved.get("origin") != "simulated":
        raise ValueError("expected saved SimLab predictions")
    # A sensor-enriched capture may have a new manifest but must have exactly
    # the same ordered RGB frames. Also verify the original capture to support
    # baseline predictions created before frame-level hashes were introduced.
    original_capture = (baseline / saved["capture"]).resolve()
    original_manifest = (original_capture / "frames.json").read_bytes()
    if hashlib.sha256(original_manifest).hexdigest() != saved["capture_sha256"]:
        raise ValueError("saved predictions' source manifest changed")
    originals = json.loads(original_manifest)["frames"]
    sources = manifest["frames"]
    if not sources or not len(sources) == len(originals) == len(saved["frames"]):
        raise ValueError("captures and saved predictions must have the same frames")
    maps = {mode: ObjectMap() for mode in MODES}
    settings = {"mobile_clock_offset_s": clock_offset_s, "pose_dropout_s": pose_dropout,
                "max_pose_gap_s": max_pose_gap_s, "max_scan_age_s": max_scan_age_s,
                "min_lidar_points": min_lidar_points}
    reports = {}
    seen = set()
    last_time = -math.inf
    output.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(prefix=".comparison-", dir=output.parent) as temp:
        work = Path(temp) / "trial"
        for mode in MODES:
            (work / mode / "masks").mkdir(parents=True)
            if mode == "estimated_lidar":
                (work / mode / "registered_depth").mkdir()
            reports[mode] = {
                "schema": saved["schema"], "origin": "simulated", "mode": mode, "settings": settings,
                "capture": os.path.relpath(capture, output / mode), "capture_sha256": manifest_sha,
                "baseline_sha256": hashlib.sha256(saved_bytes).hexdigest(),
                **{k: saved[k] for k in ("models", "labels", "threshold")}, "frames": [],
            }
        for i, (source, original, saved_frame) in enumerate(zip(sources, originals, saved["frames"], strict=True)):
            for key in ("id", "camera", "time_s"):
                if source[key] != saved_frame[key] or original[key] != saved_frame[key]:
                    raise ValueError(f"{key} mismatch at replay frame {i}")
            t, frame_id = source["time_s"], source["id"]
            if not math.isfinite(t) or t < 0 or t < last_time or frame_id in seen:
                raise ValueError("frames must have unique IDs and ordered finite capture times")
            seen.add(frame_id)
            last_time = t
            if original["intrinsics"] != source["intrinsics"]:
                raise ValueError(f"intrinsics mismatch for {frame_id}")
            _, rgb_hash = read_media(capture, source, "rgb")
            saved_hash = saved_frame.get("rgb_sha256")
            if saved_hash is None:
                _, saved_hash = read_media(original_capture, original, "rgb")
            if rgb_hash != saved_hash:
                raise ValueError(f"saved predictions belong to a different RGB image for {frame_id}")
            dense = depth_hash = None
            if source.get("depth"):
                data, depth_hash = read_media(capture, source, "depth")
                dense = np.load(data, allow_pickle=False)
                if dense.shape != (source["intrinsics"]["height"], source["intrinsics"]["width"]):
                    raise ValueError(f"unaligned dense depth for {frame_id}")
            predictions = _saved_predictions(baseline, saved_frame, work, i, source["intrinsics"])
            for mode in MODES:
                sparse = mode == "estimated_lidar"
                frame, geometry = _frame_geometry(mode, source, sensors, clock_offset_s, None if sparse else dense)
                if sparse:
                    geometry.update(registered_depth=None, registered_depth_sha256=None)
                    if frame.depth_m is not None:
                        path = Path("registered_depth", f"{i:04d}.npy")
                        np.save(work / mode / path, frame.depth_m, allow_pickle=False)
                        with (work / mode / path).open("rb") as recorded:
                            geometry.update(registered_depth=path.as_posix(),
                                            registered_depth_sha256=hashlib.file_digest(recorded, "sha256").hexdigest())
                placed = _place(frame, predictions, sparse, min_lidar_points)
                reports[mode]["frames"].append({
                    "id": frame_id, "camera": source["camera"], "time_s": t, "rgb": source["rgb"],
                    "rgb_sha256": rgb_hash, "depth_sha256": None if sparse else depth_hash,
                    **geometry, "observations": maps[mode].update(placed),
                })
        for mode, report in reports.items():
            report["objects"] = maps[mode].snapshot(last_time)
            (work / mode / "observations.json").write_text(json.dumps(report, indent=2, allow_nan=False) + "\n")
        work.rename(output)
    return reports


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--capture", type=Path, required=True)
    parser.add_argument("--baseline", type=Path, required=True)
    parser.add_argument("--out", type=Path, required=True)
    parser.add_argument("--clock-offset-s", type=float, default=0., help="residual timestamp error on moving RGB frames")
    parser.add_argument("--pose-dropout", nargs=2, type=float, metavar=("START", "END"))
    parser.add_argument("--max-pose-gap-s", type=float, default=0.25)
    parser.add_argument("--max-scan-age-s", type=float, default=0.2)
    parser.add_argument("--min-lidar-points", type=int, default=5)
    args = parser.parse_args()
    replay_trials(args.capture, args.baseline, args.out, clock_offset_s=args.clock_offset_s,
                  pose_dropout=args.pose_dropout, max_pose_gap_s=args.max_pose_gap_s,
                  max_scan_age_s=args.max_scan_age_s, min_lidar_points=args.min_lidar_points)
    print(f"Saved {len(MODES)} geometry trials in {args.out}")


if __name__ == "__main__":
    main()
