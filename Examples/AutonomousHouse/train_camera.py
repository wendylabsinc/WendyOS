"""Train the existing camera-only scorer for the house; keep all artifacts outside Git."""
import argparse
import json
from pathlib import Path
import shutil
import sys
import runpy
import tempfile
import time
from types import SimpleNamespace

import numpy as np

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT / "go/simulator/g1/tools"))
from camera_scorer import camera_descriptor, save_json, sha, _pose_success
import camera_only_scorer as scorer
from camera_runtime import Localizer, ambiguity_margin
from house.vision import CAMERA, CameraRenderer, scene_hash, valid_pose


def metrics(poses, truths, accepted):
    error = np.linalg.norm(poses[:, :2] - truths[:, :2], axis=1)
    angle = np.abs((poses[:, 2] - truths[:, 2] + np.pi) % (2 * np.pi) - np.pi) * 180 / np.pi
    correct = (error <= .3) & (angle <= 10)
    return {"samples": len(error), "success_rate": float(correct.mean()), "position_median_m": float(np.median(error)),
            "heading_median_deg": float(np.median(angle)), "accepted": int(accepted.sum()),
            "coverage": float(accepted.mean()), "accepted_correct": int((correct & accepted).sum()),
            "accepted_precision": float(correct[accepted].mean()) if accepted.any() else None}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--epochs", type=int, default=80)
    parser.add_argument("--seed", type=int, default=20261207)
    parser.add_argument("--site", type=Path, help="train rendered views of a WENDYST2 room scan; requires usd-core==26.11")
    args = parser.parse_args()
    output = args.output.resolve()
    if output.is_relative_to(ROOT):
        parser.error("keep training artifacts outside the repository")
    output.mkdir(parents=True, exist_ok=False)
    dataset = output / "dataset"
    dataset.mkdir()
    site = None
    if args.site:
        sys.path.insert(0, str(ROOT / "go/simulator/tasks"))
        from site_archive import SiteArchive
        from site_project import box
        from house.site import SiteScene
        archive = SiteArchive.read(args.site)
        importer = runpy.run_path(str(ROOT / "go/simulator/tasks/import-wendy-site.py"))
        with tempfile.TemporaryDirectory() as temporary:
            path = Path(temporary) / "model.usdz"
            path.write_bytes(archive.model)
            preview = importer["build_preview"](archive, path)
        floors = [m for m in preview["meshes"] if m["category"] == "Floor"]
        floor = max(p[2] for mesh in floors for p in mesh["vertices"])
        site = SiteScene(dict(schema="wendy.house-site.v1", preview=preview, floor_z=floor,
                             display_name=args.site.stem,
                             boxes=[box(m, floor) for m in preview["meshes"] if m not in floors]))
        save_json(output / "site-scene.json", site.data)
        shutil.copyfile(args.site, output / "source.wendysite")
    valid = site.valid_pose if site else valid_pose
    scene_digest = site.scene_hash(CAMERA) if site else scene_hash()
    renderer = CameraRenderer(site)
    started = time.monotonic()
    try:
        poses, descriptors = [], []
        lo, hi = site.bounds if site else ([-5.4, -3.3], [5.4, 3.3])
        for x in np.arange(lo[0], hi[0] + .01, .3):
            for y in np.arange(lo[1], hi[1] + .01, .3):
                if not valid((x, y)):
                    continue
                for yaw in np.arange(36) * 2 * np.pi / 36 - np.pi:
                    pose = np.array([x, y, yaw], dtype=np.float32)
                    descriptors.append(camera_descriptor(renderer.capture(pose)))
                    poses.append(pose)
        bank = dict(poses=np.array(poses), descriptors=np.array(descriptors))
        np.savez_compressed(dataset / "house-bank.npz", **bank)
        print(json.dumps({"stage": "bank", "poses": len(poses), "seconds": time.monotonic() - started}), flush=True)
        tiles = site.tiles() if site else [(x, y) for x in range(-5, 5) for y in range(-3, 3)
                 if any(valid((x + dx, y + dy)) for dx, dy in ((.2, .2), (.5, .5), (.8, .8)))]
        if len(tiles) < 24:
            raise ValueError("scan needs at least 24 clear spatial tiles for independent evaluation")
        tile_size = .5 if site else 1.
        np.random.default_rng(args.seed).shuffle(tiles)
        groups = dict(train=tiles[:-18], validation=tiles[-18:-12], calibration=tiles[-12:-6], test=tiles[-6:])
        entries = {}
        for index, (split, count) in enumerate((("train", 1600), ("validation", 400), ("calibration", 400), ("test", 500))):
            rng = np.random.default_rng(args.seed + 1000 * (index + 1))
            images, truth, tile_ids = [], [], []
            for i in range(count):
                tile = groups[split][i % len(groups[split])]
                for _ in range(500):
                    xy = np.array(tile) + rng.uniform(.05, .95, 2) * tile_size
                    if valid(xy):
                        break
                else:
                    raise ValueError("could not sample a clear camera position")
                pose = np.array([*xy, rng.uniform(-np.pi, np.pi)], dtype=np.float32)
                rgb = renderer.capture(pose)
                image = np.clip(rgb.astype(np.float32) * rng.uniform(.8, 1.2) + rng.normal(0, 1.5, rgb.shape), 0, 255).astype(np.uint8)
                images.append(image)
                truth.append(pose)
                tile_ids.append(np.rint(np.array(tile) / tile_size).astype(np.int32))
            filename = split + ".npz"
            np.savez_compressed(dataset / filename, images=np.array(images), truth=np.array(truth),
                                tile=np.array(tile_ids), room=np.full(count, "house"),
                                scenario=np.full(count, "brightness_noise"), base_pose_id=np.arange(count))
            entries[split] = {"file": filename, "sha256": sha(dataset / filename), "samples": count}
            print(json.dumps({"stage": "capture", "split": split, "samples": count}), flush=True)
        save_json(dataset / "manifest.json", {"schema": "wendy.camera-scorer-dataset.v1", "complete": True,
            "splits": entries, "rooms": {"house": {"bank_file": "house-bank.npz", "bank_sha256": sha(dataset / "house-bank.npz")}},
            "scene_sha256": scene_digest, "camera": CAMERA, "spatial_groups": groups,
            "site": site.summary() if site else None,
            "source_sha256": sha(__file__), "seed": args.seed})
    finally:
        renderer.close()
    scorer.train(SimpleNamespace(dataset=dataset, output=output / "model", seed=args.seed,
                                 epochs=args.epochs, hidden=(64, 32)))
    loaded = scorer.load_model(output / "model")
    runtime = output / "runtime"
    runtime.mkdir()
    arrays = {"mean": loaded[2], "std": loaded[3]}
    for i, layer in enumerate(layer for layer in loaded[0] if hasattr(layer, "weight")):
        arrays.update({f"w{i}": layer.weight.detach().numpy(), f"b{i}": layer.bias.detach().numpy()})
    np.savez_compressed(runtime / "runtime.npz", **arrays)
    shutil.copyfile(dataset / "house-bank.npz", runtime / "bank.npz")
    extra_files = []
    if site:
        extra_files = ["site-scene.json", "source.wendysite"]
        for name in extra_files:
            shutil.copyfile(output / name, runtime / name)
    info = {"schema": "wendy.camera-runtime.v1", "scene_sha256": scene_digest, "camera": CAMERA,
            "hidden": loaded[1]["hidden"], "calibration": loaded[1]["calibration"], "source_weights_sha256": loaded[1]["weights_sha256"],
            "files": {name: sha(runtime / name) for name in ["runtime.npz", "bank.npz", *extra_files]},
            "frame": site.preview["coordinate_frame"] if site else "house-map",
            "threshold": 1.01, "max_distance": 0., "min_margin": 100.}
    captures, banks = scorer.load_captures(dataset, "calibration")
    values = scorer.examples(captures, banks)
    raw, confidence = scorer.score(loaded, values["features"])
    selected = raw.argmax(axis=1)
    correct = values["labels"][np.arange(len(raw)), selected]
    distance = np.array([np.mean((camera_descriptor(rgb) - bank["descriptors"][candidates[chosen]]) ** 2)
                         for rgb, candidates, chosen in zip(captures["images"], values["candidates"], selected)])
    info["max_distance"] = float(np.quantile(distance[correct], .95)) if correct.any() else 0.
    margins = np.array([ambiguity_margin(scores, poses) for scores, poses in zip(raw, values["candidate_poses"])])
    # Freeze rejection thresholds on calibration captures before opening test data.
    best_coverage = 0
    for threshold in np.linspace(.5, .99, 50):
        for margin in np.linspace(0, 3, 61):
            accepted = (confidence >= threshold) & (distance <= info["max_distance"]) & (margins >= margin)
            if accepted.sum() >= 25 and correct[accepted].mean() >= .98 and accepted.sum() > best_coverage:
                best_coverage = int(accepted.sum())
                info.update(threshold=float(threshold), min_margin=float(margin))
    save_json(runtime / "runtime.json", info)
    localizer = Localizer(runtime, scene_digest)
    report = {"schema": "wendy.house-camera-evaluation.v1", "model_sha256": loaded[1]["weights_sha256"],
              "dataset_sha256": sha(dataset / "manifest.json"), "scene_sha256": scene_digest, "parameters": loaded[1]["parameters"],
              "site": site.summary() if site else None,
              "success_definition": {"position_m": .3, "heading_deg": 10}, "camera": CAMERA,
              "threshold": info["threshold"], "min_margin": info["min_margin"], "calibration_coverage": best_coverage / len(raw),
              "limitations": ["Rendered reference appearance; fixed camera height, roll, pitch and field of view.",
                              "Not tested on real camera footage. This is planar relocalization, not SLAM or object localization.",
                              "Spatially disjoint query tiles; reference bank covers the known house.",
                              "Confidence is calibrated on simulation brightness/noise variations only."]}
    captures, banks = scorer.load_captures(dataset, "test")
    split_groups = {name: set(map(tuple, group)) for name, group in groups.items()}
    if any(split_groups["test"] & split_groups[name] for name in ("train", "validation", "calibration")):
        raise ValueError("test query tiles overlap training, selection or calibration")
    values = scorer.examples(captures, banks)
    raw, confidence = scorer.score(loaded, values["features"])
    choices = raw.argmax(axis=1)
    predicted = values["candidate_poses"][np.arange(len(raw)), choices]
    report["unlearned_nearest_reference_success_rate"] = float(values["labels"][:, 0].mean())
    report["test_spatial_groups_disjoint"] = True
    accepted, timings, max_delta = [], [], 0.
    for i, rgb in enumerate(captures["images"]):
        result = localizer.infer(rgb)
        accepted.append(result["status"] == "estimated")
        timings.append(result["latency_ms"])
        if result["pose"] is not None:
            max_delta = max(max_delta, float(np.max(np.abs(predicted[i] - result["pose"]))))
    report["held_out"] = metrics(predicted, captures["truth"], np.array(accepted))
    report["numpy_pose_parity_max_difference"] = max_delta
    report["cpu_latency_ms"] = {"median": float(np.median(timings)), "p95": float(np.quantile(timings, .95))}
    report["blank_rejected"] = all(localizer.infer(np.full((90, 160, 3), x, dtype=np.uint8))["pose"] is None for x in (0, 127, 255))
    report["elapsed_seconds"] = time.monotonic() - started
    save_json(runtime / "report.json", report)
    print(json.dumps({"stage": "evaluated", **report}), flush=True)


if __name__ == "__main__":
    main()
