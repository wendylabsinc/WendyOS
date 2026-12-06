"""Capture held-out imported room maps for frozen LiDAR/RGB scorer evaluation.

Each source scan supplies known geometry. RGB is a synthetic rendering of the
imported approximation, not the phone's original video. No fitting happens here.
"""

import argparse
import hashlib
import json
from pathlib import Path
import time

import numpy as np

from camera_dataset import augmentation
from camera_scorer import CAMERA_FEATURE_NAMES, camera_descriptor, camera_features
from imported_scene import ImportedScene
from lidar_scorer import TOP_K, features, geometric_scores, matches, propose, save_json, sha


def grid_positions(world, spacing=.3):
    axes = [np.arange(lo, hi + 1e-6, spacing) for lo, hi in world.bounds]
    positions = [np.array([x, y], dtype=np.float32) for x in axes[0] for y in axes[1]]
    return np.array([xy for xy in positions if world.valid_pose(xy)], dtype=np.float32)


def sample_poses(world, count, rng):
    """Uniform rejection sampling uses map validity only, never model scores."""
    low, high = np.array(world.bounds).T
    result = []
    for _ in range(max(10000, count * 1000)):
        xy = rng.uniform(low, high).astype(np.float32)
        if world.valid_pose(xy):
            result.append([*xy, rng.uniform(-np.pi, np.pi)])
            if len(result) == count:
                return np.array(result, dtype=np.float32)
    raise ValueError(f"insufficient valid capture area for {count} poses")


def bank_for(world, output, room, max_candidates):
    positions = grid_positions(world)
    if not len(positions) or len(positions) * 24 > max_candidates:
        raise ValueError(f"room requires {len(positions)*24} candidates; allowed 1..{max_candidates}")
    poses, ranges, descriptors = [], [], []
    started = time.perf_counter()
    for xy in positions:
        for yaw in np.arange(24) * (2*np.pi/24) - np.pi:
            pose = np.array([*xy, yaw], dtype=np.float32)
            captured = world.capture(pose)
            poses.append(pose)
            ranges.append(captured["ranges"])
            descriptors.append(camera_descriptor(captured["rgb"]))
    bank = dict(poses=np.array(poses), ranges=np.array(ranges), descriptors=np.array(descriptors))
    np.savez_compressed(output/f"{room}-bank.npz", **bank)
    print(json.dumps(dict(stage="bank", room=room, candidates=len(poses), seconds=time.perf_counter()-started)), flush=True)
    return bank


def generate(args):
    if args.poses_per_room < 1:
        raise ValueError("poses per room must be positive")
    paths = [Path(p).expanduser().resolve() for p in args.site]
    if len(set(paths)) != len(paths):
        raise ValueError("duplicate site path")
    output = Path(args.output)
    output.mkdir(parents=True, exist_ok=False)
    started = time.perf_counter()
    sources = [Path(__file__).with_name(name) for name in
               ("camera_external_dataset.py", "imported_scene.py", "camera_dataset.py", "scorer_scene.py",
                "camera_scorer.py", "lidar_scorer.py")]
    # Copy the exact source before generation so later edits cannot misidentify
    # the code used to capture data. Refuse completion if it changes mid-run.
    snapshot = output/"sources"
    snapshot.mkdir()
    source_hashes = {}
    for path in sources:
        raw = path.read_bytes()
        (snapshot/path.name).write_bytes(raw)
        source_hashes[path.name] = hashlib.sha256(raw).hexdigest()
    fields = {key: [] for key in ("features", "camera_features", "labels", "candidate_poses", "candidates",
        "truth", "scenario", "room", "tile", "base_pose_id", "observed", "full_ranges", "images",
        "baselines", "simulation_ns", "host_unix_ns", "can_hit_count", "world_sha256", "grid_has_match")}
    rooms, model_hashes, feature_names = {}, set(), None
    for room_index, path in enumerate(paths):
        room = "scan_" + sha(path)[:12]
        world = ImportedScene(path, importer_path=args.importer)
        try:
            provenance = world.provenance
            if getattr(args, "distinct_rooms", False):
                provenance["physical_room_identity_verified"] = True
                provenance["physical_room_identity_source"] = "operator declared input archives are distinct physical rooms"
            model_hash = provenance.get("model_sha256")
            if model_hash is not None and model_hash in model_hashes:
                raise ValueError("duplicate exact room model; remove the repeated archive")
            model_hashes.add(model_hash)
            geometry_name = f"{room}-geometry.json"
            save_json(output/geometry_name, world.geometry())
            bank = bank_for(world, output, room, args.max_candidates)
            poses = sample_poses(world, args.poses_per_room, np.random.default_rng(args.seed + 1000*room_index))
            calibration = None
            for i, pose in enumerate(poses):
                index = len(fields["truth"])
                simulation_ns = index * 100_000_000
                capture = world.capture(pose, simulation_ns=simulation_ns)
                calibration = capture["calibration"]
                observed, rgb = augmentation(capture, args.seed + 100000 + 10000*room_index + i)
                candidates = propose(observed, bank["ranges"], TOP_K)
                feat, feature_names = features(observed, bank["ranges"][candidates])
                values = dict(features=feat, camera_features=camera_features(camera_descriptor(rgb), bank["descriptors"][candidates]),
                    labels=matches(bank["poses"][candidates], pose), candidate_poses=bank["poses"][candidates],
                    candidates=candidates, truth=pose, scenario="baseline", room=room,
                    tile=np.floor(pose[:2]).astype(int), base_pose_id=i,
                    observed=observed, full_ranges=capture["full_ranges"], images=rgb,
                    baselines=geometric_scores(observed, bank["ranges"][candidates]), simulation_ns=simulation_ns,
                    host_unix_ns=capture["host_clock"]["unix_ns"], can_hit_count=0,
                    world_sha256=capture["world_sha256"], grid_has_match=bool(matches(bank["poses"], pose).any()))
                for key, value in values.items():
                    fields[key].append(value)
            rooms[room] = dict(source_name=path.name, source_sha256=sha(path), provenance=provenance,
                geometry_file=geometry_name, geometry_sha256=sha(output/geometry_name),
                bank_file=f"{room}-bank.npz", bank_sha256=sha(output/f"{room}-bank.npz"),
                calibration=calibration, bounds=world.bounds, samples=len(poses), candidate_count=len(bank["poses"]))
            print(json.dumps(dict(stage="capture", room=room, source=path.name, samples=len(poses))), flush=True)
        finally:
            world.close()
    arrays = {key: np.array(values) for key, values in fields.items()}
    np.savez_compressed(output/"test.npz", **arrays)
    if any(sha(p) != source_hashes[p.name] for p in sources):
        raise ValueError("generation source changed during capture; dataset remains incomplete")
    save_json(output/"manifest.json", dict(schema="wendy.camera-external-dataset.v1", complete=True,
        seed=args.seed, sources=source_hashes, rooms=rooms,
        splits={"test": dict(file="test.npz", sha256=sha(output/"test.npz"), samples=len(arrays["truth"]),
                             proposal_recall=float(arrays["labels"].any(axis=1).mean()))},
        feature_names=feature_names, camera_feature_names=list(CAMERA_FEATURE_NAMES),
        clock="MUJOCO_SIMULATION", clock_scope="dataset + split; independent stationary exposures",
        candidate_grid_m=.3, candidate_grid_yaw_deg=15, shortlist=TOP_K,
        training_conditions="Frozen model evaluation only. 1.5cm Gaussian range noise, 4% dropout, brightness gain .85..1.15.",
        camera_assumption="Known synthetic reference appearance of imported geometry; no real camera footage or texture reconstruction.",
        distinct_physical_rooms_declared=bool(getattr(args, "distinct_rooms", False)),
        room_identity_caution="Physical room independence relies on operator declaration; file hashes alone cannot establish it.",
        generation_seconds=time.perf_counter()-started))
    print(json.dumps(dict(stage="complete", output=str(output), samples=len(arrays["truth"]), seconds=time.perf_counter()-started)), flush=True)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--site", action="append", required=True, help="repeat for each held-out .wendysite archive")
    parser.add_argument("--importer", help="path to the Wendy site geometry importer")
    parser.add_argument("--distinct-rooms", action="store_true", help="operator confirms these archives are distinct physical rooms")
    parser.add_argument("--output", required=True)
    parser.add_argument("--poses-per-room", type=int, default=120)
    parser.add_argument("--max-candidates", type=int, default=40000)
    parser.add_argument("--seed", type=int, default=20261208)
    generate(parser.parse_args())
