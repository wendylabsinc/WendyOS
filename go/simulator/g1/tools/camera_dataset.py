"""Paired camera/LiDAR dataset with immutable known maps and held-out room changes."""
import argparse
import hashlib
import json
from pathlib import Path
import time

import numpy as np

from lidar_scorer import (BEAMS, TOP_K, features, geometric_scores, matches,
                          propose, save_json, sha)
from camera_scorer import camera_descriptor, camera_features, CAMERA_FEATURE_NAMES
from scorer_scene import SceneWorld

SCENARIOS = ("baseline", "desk_5cm", "desk_15cm", "desk_30cm", "cans_1", "cans_5", "combined")


def camera_pair(observed, expected):
    result = camera_features(observed, expected)
    return result[0] if isinstance(result, tuple) else result


def all_tiles(world):
    return [(x, y) for x in range(6) for y in range(6)
            if any(world.valid_pose(np.array([x, y])-3+offset)
                   for offset in ([.2, .2], [.2, .8], [.5, .5], [.8, .2], [.8, .8]))]


def placement(rng, tiles, i, world):
    tile = tiles[i % len(tiles)]
    for _ in range(500):
        xy = np.array(tile)-3+rng.uniform(.15, .85, 2)
        if world.valid_pose(xy):
            return np.array([*xy, rng.uniform(-np.pi, np.pi)], dtype=np.float32), tile
    raise ValueError(f"no valid pose in tile {tile}")


def create_bank(world, output, room):
    poses, ranges, descriptors = [], [], []
    started = time.perf_counter()
    for x in np.linspace(-3, 3, 21):
        for y in np.linspace(-3, 3, 21):
            if not world.valid_pose((x, y)):
                continue
            for yaw in np.arange(24)*(2*np.pi/24)-np.pi:
                pose = np.array([x, y, yaw], dtype=np.float32)
                capture = world.capture(pose)
                poses.append(pose)
                ranges.append(capture["ranges"])
                descriptors.append(camera_descriptor(capture["rgb"]))
    result = dict(poses=np.array(poses), ranges=np.array(ranges), descriptors=np.array(descriptors))
    np.savez_compressed(output/f"{room}-bank.npz", **result)
    save_json(output/f"{room}-geometry.json", world.geometry())
    print(json.dumps({"stage": "bank", "room": room, "candidates": len(poses), "seconds": time.perf_counter()-started}), flush=True)
    return result


def augmentation(capture, seed):
    rng = np.random.default_rng(seed)
    ranges = capture["ranges"].copy()
    valid = ranges > 0
    noise = rng.normal(0, .015, len(ranges))
    ranges[valid] = np.maximum(.05, ranges[valid]+noise[valid])
    ranges[rng.random(len(ranges)) < .04] = 0
    gain = rng.uniform(.85, 1.15)
    image = np.clip(capture["rgb"].astype(np.float32)*gain, 0, 255).astype(np.uint8)
    return ranges, image


def generate(args):
    output = Path(args.output)
    output.mkdir(parents=True, exist_ok=False)
    started = time.perf_counter()
    worlds = {name: SceneWorld(name) for name in ("room_a", "room_b")}
    try:
        banks = {name: create_bank(world, output, name) for name, world in worlds.items()}
        tiles = all_tiles(worlds["room_a"])
        np.random.default_rng(args.seed).shuffle(tiles)
        if len(tiles) < 20:
            raise ValueError("insufficient spatial groups")
        groups = dict(train=tiles[:-12], validation=tiles[-12:-8], calibration=tiles[-8:-4], test=tiles[-4:])
        counts = dict(train=args.train_samples, validation=args.eval_samples, calibration=args.eval_samples,
                      test=args.test_poses)
        splits = {}
        visibility = []
        for split_index, (split, count) in enumerate(counts.items()):
            fields = {key: [] for key in ("features", "camera_features", "labels", "candidate_poses", "candidates",
                "truth", "scenario", "room", "tile", "base_pose_id", "observed", "full_ranges", "images",
                "baselines", "simulation_ns", "host_unix_ns", "can_hit_count", "world_sha256")}
            rooms = ("room_a", "room_b") if split == "test" else ("room_a",)
            for room_index, room in enumerate(rooms):
                rng = np.random.default_rng(args.seed + 1000*(split_index+1) + 100*room_index)
                room_tiles = groups[split] if room == "room_a" else all_tiles(worlds[room])
                for i in range(count):
                    pose, tile = placement(rng, room_tiles, i, worlds[room])
                    scenarios = SCENARIOS if split == "test" else ("baseline",)
                    base = None
                    for scenario in scenarios:
                        index = len(fields["truth"])
                        capture = worlds[room].capture(pose, scenario=scenario, simulation_ns=index*100_000_000)
                        observed, rgb = augmentation(capture, args.seed + 100000*split_index + 10000*room_index + i)
                        if base is None:
                            base = capture
                        if split == "test":
                            visibility.append(dict(room=room, scenario=scenario, base_pose_id=i,
                                lidar_changed_rays=int(np.count_nonzero(np.abs(capture["full_ranges"]-base["full_ranges"]) > .001)),
                                camera_changed_pixels=int(np.count_nonzero(np.any(capture["rgb"] != base["rgb"], axis=2))),
                                can_hit_count=int(capture.get("can_hit_count", 0)),
                                selected_can_hit_count=int(capture.get("selected_can_hit_count", 0))))
                        bank = banks[room]
                        candidates = propose(observed, bank["ranges"], TOP_K)
                        lidar_features, feature_names = features(observed, bank["ranges"][candidates])
                        visual_features = camera_pair(camera_descriptor(rgb), bank["descriptors"][candidates])
                        values = dict(features=lidar_features, camera_features=visual_features,
                            labels=matches(bank["poses"][candidates], pose), candidate_poses=bank["poses"][candidates],
                            candidates=candidates, truth=pose, scenario=scenario, room=room, tile=tile, base_pose_id=i,
                            observed=observed, full_ranges=capture["full_ranges"], images=rgb,
                            baselines=geometric_scores(observed, bank["ranges"][candidates]),
                            simulation_ns=index*100_000_000, host_unix_ns=capture["host_clock"]["unix_ns"],
                            can_hit_count=capture.get("can_hit_count", 0), world_sha256=capture["world_sha256"])
                        for key, value in values.items():
                            fields[key].append(value)
                    if (i+1) % 100 == 0:
                        print(json.dumps({"stage": "capture", "split": split, "room": room, "poses": i+1}), flush=True)
            arrays = {key: np.array(values) for key, values in fields.items()}
            filename = split + ".npz"
            np.savez_compressed(output/filename, **arrays)
            splits[split] = dict(file=filename, sha256=sha(output/filename), samples=len(arrays["truth"]),
                                 tiles=groups[split], seed=args.seed + 1000*(split_index+1),
                                 proposal_recall=float(arrays["labels"].any(axis=1).mean()))
        save_json(output/"visibility.json", visibility)
        source_paths = [Path(__file__), Path(__file__).with_name("scorer_scene.py"), Path(__file__).with_name("camera_scorer.py"),
                        Path(__file__).with_name("lidar_scorer.py")]
        save_json(output/"manifest.json", dict(schema="wendy.camera-scorer-dataset.v1", complete=True,
            seed=args.seed, splits=splits, feature_names=feature_names, camera_feature_names=list(CAMERA_FEATURE_NAMES),
            rooms={room: dict(geometry_file=f"{room}-geometry.json", geometry_sha256=sha(output/f"{room}-geometry.json"),
                             bank_file=f"{room}-bank.npz", bank_sha256=sha(output/f"{room}-bank.npz")) for room in worlds},
            sources={p.name: sha(p) for p in source_paths}, scenarios=list(SCENARIOS),
            clock="MUJOCO_SIMULATION", clock_scope="dataset + split; independent stationary exposures",
            test_design="Same pose/noise seed across seven world scenarios. Room B never enters training/selection/calibration.",
            training_conditions="baseline geometry only; 1.5cm Gaussian range noise, 4% dropout, brightness gain .85..1.15",
            camera_assumption="Known appearance: reference RGB rendered from unchanged map at each candidate; not geometry-only vision.",
            generation_seconds=time.perf_counter()-started))
    finally:
        for world in worlds.values():
            world.close()
    print(json.dumps({"stage": "complete", "output": str(output), "seconds": time.perf_counter()-started}), flush=True)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--output", required=True)
    parser.add_argument("--seed", type=int, default=20261207)
    parser.add_argument("--train-samples", type=int, default=1600)
    parser.add_argument("--eval-samples", type=int, default=400)
    parser.add_argument("--test-poses", type=int, default=120)
    generate(parser.parse_args())
