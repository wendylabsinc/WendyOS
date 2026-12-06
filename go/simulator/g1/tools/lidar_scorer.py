"""Local LiDAR candidate-scoring experiment. No ROS, network or motion commands.

Generate a fixed MuJoCo map bank and spatially separated observations, train a
small residual-feature MLP, then evaluate once against geometric baselines.
Only observed/expected range comparisons enter the scorer; poses are labels.
"""

import argparse
import base64
import copy
import hashlib
import json
import math
from pathlib import Path
import sys
import time
from types import SimpleNamespace

import mujoco
import numpy as np

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from g1_sim.data_capture import Capture, encode, fixture_runtime, geometry, host_clock
from g1_sim.lidar import DIRECTIONS, Lidar, RAY_COUNT

VERSION = "wendy.lidar-scorer.v1"
BEAMS = np.arange(0, RAY_COUNT, 5)
COARSE = np.arange(0, len(BEAMS), 6)
POSITION_TOLERANCE = .30
YAW_TOLERANCE = math.radians(10)
TOP_K = 32
PROFILES = ("clean", "noise", "foreground", "moved_prop")


def sha(path):
    h = hashlib.sha256()
    with Path(path).open("rb") as f:
        for chunk in iter(lambda: f.read(1024 * 1024), b""):
            h.update(chunk)
    return h.hexdigest()


def save_json(path, value):
    with Path(path).open("x") as f:
        json.dump(value, f, indent=2, allow_nan=False)
        f.write("\n")


def wrap(angle):
    return (angle + np.pi) % (2 * np.pi) - np.pi


def errors(poses, truth):
    return np.linalg.norm(poses[..., :2] - truth[..., :2], axis=-1), np.abs(wrap(poses[..., 2] - truth[..., 2]))


def matches(poses, truth):
    position, yaw = errors(poses, truth)
    return (position <= POSITION_TOLERANCE) & (yaw <= YAW_TOLERANCE)


class World:
    def __init__(self):
        self.runtime = fixture_runtime()
        self.model, self.data = self.runtime.sim.model, self.runtime.sim.data
        self.lidar = Lidar()
        self.prop = self.model.geom("box").id
        self.original_prop = self.model.geom_pos[self.prop].copy()

    def scan(self, pose, *, simulation_ns=0, prop_delta=None):
        self.model.geom_pos[self.prop] = self.original_prop
        if prop_delta is not None:
            self.model.geom_pos[self.prop, :2] += prop_delta
        self.data.mocap_pos[0] = [*pose[:2], 1.]
        self.data.mocap_quat[0] = [math.cos(pose[2]/2), 0, 0, math.sin(pose[2]/2)]
        self.data.time = simulation_ns / 1e9
        mujoco.mj_forward(self.model, self.data)
        self.acquisition_host = host_clock()
        sample = SimpleNamespace(model=self.model, data=self.data, lidar_id=self.model.site("lidar").id,
                                 epoch=0, wall_timestamp_ns=self.acquisition_host["unix_ns"],
                                 geom_group=np.array([1, 0, 0, 0, 0, 0], dtype=np.uint8))
        cloud = self.lidar.sample(sample)
        ranges = np.zeros(RAY_COUNT, dtype=np.float32)
        ranges[cloud["ray_indices"]] = np.linalg.norm(cloud["xyz"], axis=1)
        return ranges[BEAMS]


def valid_pose(xy):
    # Keep the sensor rig clear of the fixture prop, including its perturbations.
    return not (1.0 < xy[0] < 3.0 and 0.0 < xy[1] < 2.0)


def split_tiles(seed):
    tiles = [(x, y) for x in range(6) for y in range(6)
             if valid_pose((x - 2.5, y - 2.5))]
    np.random.default_rng(seed).shuffle(tiles)
    return dict(train=tiles[:-12], validation=tiles[-12:-8], calibration=tiles[-8:-4], test=tiles[-4:])


def propose(observed, bank, k=TOP_K):
    """Fixed global map search. This function never receives ground truth."""
    valid = observed[COARSE] > 0
    if valid.sum() < 4:
        raise ValueError("insufficient LiDAR returns for candidate search")
    residual = np.abs(bank[:, COARSE][:, valid] - observed[COARSE][valid])
    costs = np.minimum(residual, 1.).mean(axis=1)
    # Stable tie handling avoids ground-truth-dependent candidate ordering.
    indices = np.argsort(costs, kind="stable")[:k]
    return indices


def features(observed, expected):
    """36 translation/yaw-independent residual statistics; no pose or IDs."""
    expected = np.atleast_2d(expected)
    valid = observed > 0
    if valid.sum() < 12:
        raise ValueError("insufficient LiDAR returns for scoring")
    residual = expected[:, valid] - observed[valid]
    absolute = np.abs(residual)
    result = []
    names = []
    def add(name, value):
        names.append(name)
        result.append(value)
    add("valid_fraction", np.full(len(expected), valid.mean()))
    add("expected_missing_fraction", (expected[:, valid] == 0).mean(axis=1))
    for q in (.1, .25, .5, .75, .9, .95):
        add(f"absolute_q{q}", np.quantile(absolute, q, axis=1))
    for cap in (.1, .25, .5, 1., 2.):
        add(f"clipped_mean_{cap}", np.minimum(absolute, cap).mean(axis=1))
    for threshold in (.05, .1, .2, .4, .8):
        add(f"inlier_{threshold}", (absolute < threshold).mean(axis=1))
    add("positive_residual_fraction", (residual > .2).mean(axis=1))
    add("negative_residual_fraction", (residual < -.2).mean(axis=1))
    for ring in range(5):
        mask = valid & ((BEAMS // 360) == ring)
        diff = np.abs(expected[:, mask] - observed[mask])
        add(f"ring_{ring}_valid", np.full(len(expected), mask.sum() / 72))
        add(f"ring_{ring}_clipped", np.minimum(diff, 1.).mean(axis=1) if mask.any() else np.ones(len(expected)))
        add(f"ring_{ring}_inliers", (diff < .2).mean(axis=1) if mask.any() else np.zeros(len(expected)))
    add("observed_mean_range", np.full(len(expected), observed[valid].mean()))
    return np.array(result, dtype=np.float32).T, names


def geometric_scores(observed, expected):
    residual = np.abs(expected[:, observed > 0] - observed[observed > 0])
    return np.stack([
        -np.minimum(residual, 1.).mean(axis=1),
        -np.sort(residual, axis=1)[:, :max(1, int(residual.shape[1] * .8))].mean(axis=1),
        (residual < .2).mean(axis=1),
    ], axis=1)


def corrupt(ranges, rng, profile):
    result = ranges.copy()
    if profile != "clean":
        valid = result > 0
        result[valid] = np.maximum(.05, result[valid] + rng.normal(0, .03, valid.sum()))
        result[rng.random(len(result)) < .12] = 0
    if profile == "foreground":
        # Declared synthetic occlusion, not a physical person model.
        angle = rng.uniform(-np.pi, np.pi)
        width = rng.uniform(.3, 1.3)
        azimuth = (BEAMS % 360) * (2*np.pi / 360) - np.pi
        blocked = (np.abs(wrap(azimuth-angle)) < width/2) & (result > 0)
        result[blocked] = np.minimum(result[blocked], rng.uniform(.4, 1.5))
    return result


def generate(args):
    out = Path(args.output)
    out.mkdir(parents=True, exist_ok=False)
    start = time.perf_counter()
    world = World()
    map_geometry = geometry(world.model, world.data)
    save_json(out / "geometry.json", map_geometry)
    poses = np.array([(x, y, yaw) for x in np.linspace(-3, 3, 21)
                      for y in np.linspace(-3, 3, 21) if valid_pose((x, y))
                      for yaw in np.arange(24) * (2*np.pi/24) - np.pi], dtype=np.float32)
    bank = np.stack([world.scan(pose) for pose in poses])
    np.savez_compressed(out / "map-bank.npz", poses=poses, ranges=bank, beams=BEAMS)
    print(json.dumps({"stage": "map_bank", "candidates": len(poses), "seconds": time.perf_counter()-start}), flush=True)
    splits = split_tiles(args.seed)
    counts = dict(train=args.train_samples, validation=args.eval_samples,
                  calibration=args.eval_samples, test=args.eval_samples)
    manifests = {}
    for split_id, (split, tiles) in enumerate(splits.items()):
        rng = np.random.default_rng(args.seed + 1000 * (split_id+1))
        all_ranges, all_poses, all_candidates, all_features, all_labels, all_baselines = [], [], [], [], [], []
        profile_ids, tile_ids, host_times, prop_deltas = [], [], [], []
        for i in range(counts[split]):
            tile = tiles[i % len(tiles)]
            # A 0.15m guard on both sides separates adjacent split tiles.
            xy = np.array(tile) - 3 + rng.uniform(.15, .85, 2)
            if not valid_pose(xy):
                raise ValueError("split tile overlaps fixture prop exclusion")
            truth = np.array([*xy, rng.uniform(-np.pi, np.pi)], dtype=np.float32)
            profile_id = int(rng.integers(len(PROFILES)))
            profile = PROFILES[profile_id]
            delta = rng.uniform(-.45, .45, 2) if profile == "moved_prop" else None
            measured = world.scan(truth, simulation_ns=i * 100_000_000, prop_delta=delta)
            acquired = world.acquisition_host["unix_ns"]
            measured = corrupt(measured, rng, profile)
            candidates = propose(measured, bank)
            feat, feature_names = features(measured, bank[candidates])
            all_ranges.append(measured)
            all_poses.append(truth)
            all_candidates.append(candidates)
            all_features.append(feat)
            all_labels.append(matches(poses[candidates], truth))
            all_baselines.append(geometric_scores(measured, bank[candidates]))
            profile_ids.append(profile_id)
            tile_ids.append(tile)
            host_times.append(acquired)
            prop_deltas.append(delta if delta is not None else [0., 0.])
            if (i+1) % 250 == 0:
                print(json.dumps({"stage": "generate", "split": split, "samples": i+1}), flush=True)
        filename = split + ".npz"
        np.savez_compressed(out / filename, observed=np.array(all_ranges), truth=np.array(all_poses),
                            candidates=np.array(all_candidates), features=np.array(all_features),
                            labels=np.array(all_labels), baselines=np.array(all_baselines),
                            profile=np.array(profile_ids), tile=np.array(tile_ids),
                            simulation_ns=np.arange(counts[split], dtype=np.int64)*100_000_000,
                            prop_delta_m=np.array(prop_deltas, dtype=np.float32),
                            host_unix_ns=np.array(host_times, dtype=np.int64))
        manifests[split] = {"file": filename, "sha256": sha(out/filename), "samples": counts[split],
                            "tiles": tiles, "seed": args.seed + 1000*(split_id+1),
                            "proposal_recall": float(np.array(all_labels).any(axis=1).mean())}
    save_json(out / "manifest.json", {
        "schema": VERSION, "complete": True, "seed": args.seed, "splits": manifests,
        "feature_names": feature_names, "profiles": PROFILES,
        "map_bank_sha256": sha(out/"map-bank.npz"), "geometry_sha256": sha(out/"geometry.json"),
        "source_sha256": sha(__file__), "mujoco_version": mujoco.__version__, "host_clock": host_clock(),
        "clock": "MUJOCO_SIMULATION", "clock_scope": "dataset directory + split; independent pose exposures, not a trajectory",
        "spatial_guard_m": .15, "position_tolerance_m": POSITION_TOLERANCE,
        "yaw_tolerance_deg": math.degrees(YAW_TOLERANCE), "candidate_count": len(poses),
        "candidate_grid_m": .3, "candidate_grid_yaw_deg": 15, "shortlist": TOP_K,
        "sensor": "360 selected beams from the simulator five-ring ideal lidar; noise profiles declared",
        "generation_seconds": time.perf_counter()-start})
    print(json.dumps({"stage": "generated", "output": str(out), "splits": manifests}), flush=True)


def dataset(root, split):
    root = Path(root)
    manifest = json.loads((root / "manifest.json").read_text())
    if manifest["schema"] != VERSION or not manifest["complete"]:
        raise ValueError("unsupported or incomplete dataset")
    info = manifest["splits"][split]
    path = root / info["file"]
    if sha(path) != info["sha256"] or sha(root/"map-bank.npz") != manifest["map_bank_sha256"]:
        raise ValueError("dataset checksum mismatch")
    with np.load(path, allow_pickle=False) as archive:
        samples = {key: archive[key] for key in archive.files}
    return samples, manifest


def make_model(dimension):
    import torch
    return torch.nn.Sequential(torch.nn.Linear(dimension, 64), torch.nn.ReLU(),
                               torch.nn.Linear(64, 32), torch.nn.ReLU(), torch.nn.Linear(32, 1))


def logits(model, features_, mean, std):
    import torch
    with torch.inference_mode():
        return model(torch.from_numpy((features_-mean)/std)).squeeze(-1).numpy()


def select_success(scores, labels):
    winners = np.argmax(scores, axis=1)
    return labels[np.arange(len(labels)), winners]


def train(args):
    import torch
    torch.set_num_threads(2)
    torch.manual_seed(args.seed)
    rng = np.random.default_rng(args.seed)
    out = Path(args.output)
    out.mkdir(parents=True, exist_ok=False)
    training, manifest = dataset(args.dataset, "train")
    validation, _ = dataset(args.dataset, "validation")
    mean = training["features"].mean(axis=(0, 1))
    std = np.maximum(training["features"].std(axis=(0, 1)), .01)
    x = torch.from_numpy(((training["features"]-mean)/std).reshape(-1, len(mean)))
    y = torch.from_numpy(training["labels"].astype(np.float32).reshape(-1, 1))
    model = make_model(len(mean))
    optimizer = torch.optim.AdamW(model.parameters(), lr=.001, weight_decay=.001)
    loss_fn = torch.nn.BCEWithLogitsLoss(pos_weight=torch.tensor([(len(y)-y.sum())/max(float(y.sum()), 1)]))
    best = None
    best_success = -1
    history = []
    started = time.perf_counter()
    for epoch in range(args.epochs):
        model.train()
        order = rng.permutation(len(x))
        total_loss = 0.
        for begin in range(0, len(x), 1024):
            indices = order[begin:begin+1024]
            optimizer.zero_grad()
            loss = loss_fn(model(x[indices]), y[indices])
            loss.backward()
            optimizer.step()
            total_loss += float(loss.detach()) * len(indices)
        model.train(False)
        scores = logits(model, validation["features"], mean, std)
        success = float(select_success(scores, validation["labels"]).mean())
        metric = {"epoch": epoch+1, "loss": total_loss/len(x), "validation_success": success}
        history.append(metric)
        print(json.dumps(metric), flush=True)
        if success > best_success:
            best_success = success
            best = copy.deepcopy(model.state_dict())
            best_epoch = epoch+1
    model.load_state_dict(best)
    model.train(False)
    # Calibration gets its own spatial split; neither fit uses test observations.
    calibration, _ = dataset(args.dataset, "calibration")
    raw = logits(model, calibration["features"], mean, std)
    winners = raw.argmax(axis=1)
    top = raw[np.arange(len(raw)), winners]
    correct = select_success(raw, calibration["labels"]).astype(np.float32)
    # Monotone Platt calibration of selected-candidate scores, not softmax.
    a = torch.tensor(0., requires_grad=True)
    b = torch.tensor(0., requires_grad=True)
    opt = torch.optim.Adam([a, b], lr=.03)
    for _ in range(500):
        opt.zero_grad()
        loss = torch.nn.functional.binary_cross_entropy_with_logits(
            torch.nn.functional.softplus(a)*torch.from_numpy(top)+b, torch.from_numpy(correct))
        loss.backward()
        opt.step()
    scale, bias = float(torch.nn.functional.softplus(a).detach()), float(b.detach())
    baseline_names = ["clipped_l1", "trimmed_l1_80pct", "inlier_fraction_20cm"]
    baseline_validation = [float(select_success(validation["baselines"][:, :, i], validation["labels"]).mean()) for i in range(3)]
    baseline_index = int(np.argmax(baseline_validation))
    # Store only tensor weights and JSON metadata, never a pickled model object.
    torch.save(best, out / "weights.pt")
    np.savez(out / "normalization.npz", mean=mean, std=std)
    save_json(out / "model.json", {
        "schema": VERSION, "dimension": len(mean), "parameters": sum(p.numel() for p in model.parameters()),
        "feature_names": manifest["feature_names"], "best_epoch": best_epoch,
        "validation_success": best_success, "calibration": {"scale": scale, "bias": bias, "samples": len(top)},
        "baseline_names": baseline_names, "baseline_validation_success": baseline_validation,
        "selected_baseline": baseline_index, "dataset_manifest_sha256": sha(Path(args.dataset)/"manifest.json"),
        "map_bank_sha256": manifest["map_bank_sha256"], "weights_sha256": sha(out/"weights.pt"),
        "normalization_sha256": sha(out/"normalization.npz"), "source_sha256": sha(__file__),
        "seed": args.seed, "torch_version": str(torch.__version__), "device": "cpu", "cpu_threads": 2,
        "training_seconds": time.perf_counter()-started})
    save_json(out / "history.json", history)
    print(json.dumps({"stage": "trained", "output": str(out), "best_epoch": best_epoch,
                      "validation_success": best_success, "baseline_validation": baseline_validation}), flush=True)


def load_model(root):
    import torch
    torch.set_num_threads(2)
    root = Path(root)
    metadata = json.loads((root/"model.json").read_text())
    if metadata["schema"] != VERSION or sha(root/"weights.pt") != metadata["weights_sha256"] or sha(root/"normalization.npz") != metadata["normalization_sha256"]:
        raise ValueError("model checksum/schema mismatch")
    model = make_model(metadata["dimension"])
    model.load_state_dict(torch.load(root/"weights.pt", map_location="cpu", weights_only=True))
    model.train(False)
    with np.load(root/"normalization.npz", allow_pickle=False) as data:
        mean, std = data["mean"], data["std"]
    return model, metadata, mean, std


def sigmoid(x):
    return 1/(1+np.exp(-np.clip(x, -50, 50)))


def metrics(scores, samples, bank_poses, confidence=None):
    chosen = scores.argmax(axis=1)
    predicted = bank_poses[samples["candidates"][np.arange(len(chosen)), chosen]]
    position, yaw = errors(predicted, samples["truth"])
    success = select_success(scores, samples["labels"])
    result = {"samples": len(chosen), "success_rate": float(success.mean()),
              "position_median_m": float(np.median(position)), "position_p95_m": float(np.quantile(position, .95)),
              "yaw_median_deg": float(np.degrees(np.median(yaw))), "yaw_p95_deg": float(np.degrees(np.quantile(yaw, .95))),
              "by_profile": {name: {"samples": int((samples["profile"] == i).sum()),
                                     "success_rate": float(success[samples["profile"] == i].mean())}
                             for i, name in enumerate(PROFILES) if (samples["profile"] == i).any()}}
    if confidence is not None:
        selected = confidence >= .9
        bins = []
        for lo, hi in zip(np.arange(0, 1, .1), np.arange(.1, 1.1, .1)):
            mask = (confidence >= lo) & (confidence < hi)
            if mask.any():
                bins.append({"count": int(mask.sum()), "mean_confidence": float(confidence[mask].mean()),
                             "accuracy": float(success[mask].mean())})
        result.update(brier=float(np.mean((confidence-success)**2)), calibration_bins=bins,
                      confidence_90_coverage=float(selected.mean()),
                      confidence_90_accuracy=float(success[selected].mean()) if selected.any() else None,
                      confident_wrong=int((selected & ~success).sum()))
    return result


def evaluate(args):
    model, meta, mean, std = load_model(args.model)
    if sha(Path(args.dataset)/"manifest.json") != meta["dataset_manifest_sha256"]:
        raise ValueError("model was trained with a different dataset manifest")
    test, manifest = dataset(args.dataset, "test")
    with np.load(Path(args.dataset)/"map-bank.npz", allow_pickle=False) as bank:
        poses, ranges = bank["poses"], bank["ranges"]
    scores = logits(model, test["features"], mean, std)
    confidence = sigmoid(scores.max(axis=1)*meta["calibration"]["scale"] + meta["calibration"]["bias"])
    baseline = test["baselines"][:, :, meta["selected_baseline"]]
    learned_success = select_success(scores, test["labels"])
    baseline_success = select_success(baseline, test["labels"])
    rng = np.random.default_rng(42)
    delta = learned_success.astype(float)-baseline_success.astype(float)
    # Spatially clustered bootstrap, not falsely independent candidate pairs.
    groups = np.unique(test["tile"], axis=0)
    group_deltas = [delta[(test["tile"] == tile).all(axis=1)] for tile in groups]
    boot = [float(np.concatenate([group_deltas[i] for i in rng.integers(len(groups), size=len(groups))]).mean()) for _ in range(1000)]
    latency = []
    for observed in test["observed"][:50]:
        start = time.perf_counter()
        indices = propose(observed, ranges)
        feat, _ = features(observed, ranges[indices])
        logits(model, feat, mean, std)
        latency.append((time.perf_counter()-start)*1000)
    report = {"schema": VERSION, "model_sha256": sha(Path(args.model)/"weights.pt"),
              "dataset_manifest_sha256": sha(Path(args.dataset)/"manifest.json"),
              "success_definition": {"position_m": POSITION_TOLERANCE, "heading_deg": math.degrees(YAW_TOLERANCE)},
              "parameters": meta["parameters"], "test_spatial_groups": len(groups),
              "proposal_recall": float(test["labels"].any(axis=1).mean()),
              "learned": metrics(scores, test, poses, confidence),
              "baseline_name": meta["baseline_names"][meta["selected_baseline"]],
              "baseline": metrics(baseline, test, poses),
              "success_delta": float(delta.mean()), "spatial_bootstrap_95pct_delta": np.quantile(boot, [.025, .975]).tolist(),
              "cpu_search_and_score_p50_ms": float(np.median(latency)), "cpu_search_and_score_p95_ms": float(np.quantile(latency, .95)),
              "limitations": ["One synthetic room and ideal five-ring LiDAR, not physical robot validation.",
                              "Global search uses a fixed 0.3m/15-degree map bank; no pose refinement.",
                              "Only four held-out spatial groups; uncertainty estimates remain preliminary.",
                              "Confidence is calibrated for these simulated profiles, not arbitrary out-of-distribution scans."]}
    save_json(args.output, report)
    print(json.dumps(report, indent=2), flush=True)


def predict(args):
    model, meta, mean, std = load_model(args.model)
    if sha(args.map_bank) != meta["map_bank_sha256"]:
        raise ValueError("map bank differs from training geometry")
    with np.load(args.map_bank, allow_pickle=False) as bank:
        poses, ranges = bank["poses"], bank["ranges"]
    observed = np.load(args.scan, allow_pickle=False)
    if observed.shape != (len(BEAMS),) or not np.isfinite(observed).all() or (observed < 0).any():
        raise ValueError("scan must have 360 finite nonnegative ranges; zero means absent")
    try:
        candidates = propose(observed, ranges)
        feat, _ = features(observed, ranges[candidates])
    except ValueError as exc:
        print(json.dumps({"status": "unknown", "reason": str(exc), "confidence": 0.}))
        return
    score = logits(model, feat, mean, std)
    order = np.argsort(-score)[:3]
    best = order[0]
    confidence = float(sigmoid(score[best]*meta["calibration"]["scale"] + meta["calibration"]["bias"]))
    print(json.dumps({"status": "estimated" if confidence >= .9 else "uncertain", "confidence": confidence,
                      "pose_xy_yaw_rad": poses[candidates[best]].tolist(),
                      "alternatives": [poses[candidates[i]].tolist() for i in order],
                      "confidence_scope": "within 0.30m and 10 degrees on the simulated calibration distribution"}, indent=2))


def export_capture(args):
    """Export measured training observations through the existing Wendy Data spool."""
    samples, manifest = dataset(args.dataset, args.split)
    path = Path(args.dataset) / "geometry.json"
    if sha(path) != manifest["geometry_sha256"]:
        raise ValueError("geometry checksum mismatch")
    known_geometry = json.loads(path.read_text())
    map_id = hashlib.sha256(encode(known_geometry)).hexdigest()
    capture = Capture(args.output, max_frames=len(samples["observed"]))
    try:
        capture.write("geometry", {"map_sha256": map_id, "geometry": known_geometry}, 0, 0)
        for i, measured in enumerate(samples["observed"]):
            valid = measured > 0
            xyz = (DIRECTIONS[BEAMS[valid]] * measured[valid, None]).astype("<f4")
            x, y, yaw = map(float, samples["truth"][i])
            c, s = math.cos(yaw), math.sin(yaw)
            payload = {
                "synthetic": True, "map_sha256": map_id, "clock": "MUJOCO_SIMULATION",
                "clock_scope": f"{capture.run_id}/0", "split": args.split,
                "source_dataset_sha256": sha(Path(args.dataset)/"manifest.json"),
                "source_sample_index": i, "host_unix_ns": int(samples["host_unix_ns"][i]),
                "noise_profile": PROFILES[int(samples["profile"][i])],
                "prop_delta_m": samples["prop_delta_m"][i].tolist(),
                "lidar": {"frame": "lidar_link", "encoding": "xyz-float32-le",
                          "ray_count": RAY_COUNT, "count": len(xyz), "ray_indices": BEAMS[valid].tolist(),
                          "selected_ray_indices": BEAMS.tolist(), "data_base64": base64.b64encode(xyz.tobytes()).decode()},
                "calibration": {"body_from_lidar": {"position_m": [.1, 0., .1],
                                "rotation_row_major": [1., 0., 0., 0., 1., 0., 0., 0., 1.]}},
                "labels": {"usage": "ground truth for training/evaluation only",
                           "world_from_body": {"position_m": [x, y, 1.],
                                               "rotation_row_major": [c, -s, 0., s, c, 0., 0., 0., 1.]}},
            }
            capture.write("sample", payload, int(samples["simulation_ns"][i]), 0)
            capture.frames += 1
    except BaseException as exc:
        capture.close(exc)
        raise
    capture.close()
    print((capture.path / "manifest.json").read_text())


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    gen = commands.add_parser("generate")
    gen.add_argument("--output", required=True)
    gen.add_argument("--seed", type=int, default=20261206)
    gen.add_argument("--train-samples", type=int, default=2400)
    gen.add_argument("--eval-samples", type=int, default=600)
    gen.set_defaults(run=generate)
    tr = commands.add_parser("train")
    tr.add_argument("--dataset", required=True)
    tr.add_argument("--output", required=True)
    tr.add_argument("--epochs", type=int, default=35)
    tr.add_argument("--seed", type=int, default=7)
    tr.set_defaults(run=train)
    ev = commands.add_parser("evaluate")
    ev.add_argument("--dataset", required=True)
    ev.add_argument("--model", required=True)
    ev.add_argument("--output", required=True)
    ev.set_defaults(run=evaluate)
    pred = commands.add_parser("predict")
    pred.add_argument("--model", required=True)
    pred.add_argument("--map-bank", required=True)
    pred.add_argument("--scan", required=True)
    pred.set_defaults(run=predict)
    export = commands.add_parser("export-capture")
    export.add_argument("--dataset", required=True)
    export.add_argument("--split", choices=("train", "validation", "calibration", "test"), required=True)
    export.add_argument("--output", required=True)
    export.set_defaults(run=export_capture)
    args = parser.parse_args()
    args.run(args)


if __name__ == "__main__":
    main()
