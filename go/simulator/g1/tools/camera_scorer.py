"""Train paired LiDAR-only and LiDAR/RGB candidate scorers on simulator data.

RGB comparisons require rendered or captured reference appearance at candidate
poses. A bare untextured mesh does not supply these appearance references.
Only range/image comparison features enter the heads; poses remain labels.
"""

import argparse
import copy
import hashlib
import json
from pathlib import Path
import time

import numpy as np
from PIL import Image

VERSION = "wendy.camera-fusion.v1"
POSITION_TOLERANCE = .30
YAW_TOLERANCE = np.deg2rad(10.)
GRID = 8
DESCRIPTOR_SIZE = GRID * GRID * 5
CAMERA_FEATURE_NAMES = (
    *[f"rgb_{channel}_{stat}" for channel in ("r", "g", "b") for stat in ("mae", "median", "q90", "rmse")],
    "quadrant_tl_mae", "quadrant_tr_mae", "quadrant_bl_mae", "quadrant_br_mae",
    "luminance_correlation", "normalized_luminance_mae", "normalized_luminance_rmse",
    "gradient_x_mae", "gradient_x_cosine", "gradient_y_mae", "gradient_y_cosine",
    "centered_rgb_cosine", "mean_r_difference", "mean_g_difference", "mean_b_difference", "rgb_cosine",
)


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


def camera_descriptor(rgb):
    """320 float32 values: an 8x8 RGB grid and luminance X/Y gradients."""
    rgb = np.asarray(rgb)
    if rgb.ndim != 3 or rgb.shape[2] != 3 or min(rgb.shape[:2]) < GRID or rgb.dtype != np.uint8:
        raise ValueError("camera image must be RGB uint8 and at least 8x8")
    small = np.asarray(Image.fromarray(rgb).resize((GRID, GRID), Image.Resampling.BOX), dtype=np.float32) / 255.
    gray = small @ np.array([.299, .587, .114], dtype=np.float32)
    gy, gx = np.gradient(gray)
    return np.concatenate([small.reshape(-1), gx.reshape(-1), gy.reshape(-1)]).astype(np.float32)


def _cosine(a, b):
    numerator = (a*b).sum(axis=-1)
    norm_a, norm_b = np.linalg.norm(a, axis=-1), np.linalg.norm(b, axis=-1)
    denominator = norm_a * norm_b
    result = np.divide(numerator, denominator, out=np.zeros_like(numerator), where=denominator > 1e-8)
    return np.where((norm_a < 1e-8) & (norm_b < 1e-8), 1., np.clip(result, -1., 1.))


def camera_features(observed_descriptor, expected_descriptors):
    """Return N x 28 image-comparison features, without coordinates or IDs."""
    observed = np.asarray(observed_descriptor, dtype=np.float32)
    expected = np.atleast_2d(np.asarray(expected_descriptors, dtype=np.float32))
    if observed.shape != (DESCRIPTOR_SIZE,) or expected.shape[1] != DESCRIPTOR_SIZE:
        raise ValueError("camera descriptors must have 320 values")
    if not np.isfinite(observed).all() or not np.isfinite(expected).all():
        raise ValueError("non-finite camera descriptor")
    rgb = observed[:192].reshape(GRID, GRID, 3)
    references = expected[:, :192].reshape(-1, GRID, GRID, 3)
    diff = np.abs(references-rgb)
    out = []
    for channel in range(3):
        d = diff[..., channel].reshape(len(expected), -1)
        out.extend([d.mean(axis=1), np.median(d, axis=1), np.quantile(d, .9, axis=1), np.sqrt((d*d).mean(axis=1))])
    for rows, cols in ((slice(0, 4), slice(0, 4)), (slice(0, 4), slice(4, 8)),
                       (slice(4, 8), slice(0, 4)), (slice(4, 8), slice(4, 8))):
        out.append(diff[:, rows, cols].mean(axis=(1, 2, 3)))
    weights = np.array([.299, .587, .114], dtype=np.float32)
    gray = (rgb @ weights).reshape(-1)
    ref_gray = (references @ weights).reshape(len(expected), -1)
    centered = gray-gray.mean()
    ref_centered = ref_gray-ref_gray.mean(axis=1, keepdims=True)
    normalized = centered / max(float(centered.std()), .02)
    ref_normalized = ref_centered / np.maximum(ref_centered.std(axis=1, keepdims=True), .02)
    normalized_diff = ref_normalized-normalized
    out.extend([_cosine(ref_centered, centered), np.abs(normalized_diff).mean(axis=1),
                np.sqrt((normalized_diff**2).mean(axis=1))])
    for start in (192, 256):
        grad = observed[start:start+64]
        ref_grad = expected[:, start:start+64]
        out.extend([np.abs(ref_grad-grad).mean(axis=1), _cosine(ref_grad, grad)])
    flat = rgb.reshape(-1)
    ref_flat = references.reshape(len(expected), -1)
    out.append(_cosine(ref_flat-ref_flat.mean(axis=1, keepdims=True), flat-flat.mean()))
    means = np.abs(references.mean(axis=(1, 2))-rgb.mean(axis=(0, 1)))
    out.extend([means[:, i] for i in range(3)])
    out.append(_cosine(ref_flat, flat))
    return np.stack(out, axis=1).astype(np.float32)


def _pose_success(candidate_poses, truth):
    delta = candidate_poses-truth[:, None, :]
    distance = np.linalg.norm(delta[..., :2], axis=-1)
    yaw = np.abs((delta[..., 2]+np.pi) % (2*np.pi)-np.pi)
    return (distance <= POSITION_TOLERANCE) & (yaw <= YAW_TOLERANCE)


def load_split(root, split):
    root = Path(root)
    manifest = json.loads((root / "manifest.json").read_text())
    if not manifest.get("complete"):
        raise ValueError("dataset is incomplete")
    entry = manifest["splits"][split]
    relative = Path(entry["file"])
    if relative.is_absolute() or ".." in relative.parts:
        raise ValueError("split file must remain inside dataset")
    path = root / relative
    if sha(path) != entry["sha256"]:
        raise ValueError("dataset checksum mismatch")
    with np.load(path, allow_pickle=False) as archive:
        data = {key: archive[key] for key in archive.files}
    required = ("features", "camera_features", "labels", "candidate_poses", "truth", "scenario", "room", "tile")
    if any(key not in data for key in required):
        raise ValueError("dataset missing required fusion field")
    n, k = data["labels"].shape
    if not n or not k or data["features"].shape != (n, k, 36) or data["camera_features"].shape != (n, k, len(CAMERA_FEATURE_NAMES)):
        raise ValueError("invalid candidate feature shape")
    if data["candidate_poses"].shape != (n, k, 3) or data["truth"].shape != (n, 3) or data["tile"].shape != (n, 2):
        raise ValueError("invalid pose or split tile shape")
    for key in ("features", "camera_features", "candidate_poses", "truth"):
        if not np.isfinite(data[key]).all():
            raise ValueError(f"non-finite {key}")
    for key in ("room", "scenario"):
        if data[key].shape != (n,) or data[key].dtype.kind not in ("U", "S"):
            raise ValueError(f"invalid {key}")
        data[key] = data[key].astype(str)
    if not np.array_equal(data["labels"], _pose_success(data["candidate_poses"], data["truth"])):
        raise ValueError("labels disagree with declared pose tolerances")
    return data, manifest


def spatial_groups(data):
    return set((str(room), int(tile[0]), int(tile[1])) for room, tile in zip(data["room"], data["tile"]))


def require_disjoint(splits):
    names = list(splits)
    for i, a in enumerate(names):
        for b in names[i+1:]:
            if spatial_groups(splits[a]) & spatial_groups(splits[b]):
                raise ValueError(f"spatial groups overlap between {a} and {b}")


def inputs(data, variant):
    if variant == "lidar":
        return data["features"].astype(np.float32)
    if variant == "fusion":
        return np.concatenate([data["features"], data["camera_features"]], axis=-1).astype(np.float32)
    raise ValueError("variant must be lidar or fusion")


def make_model(dimension, hidden=(64, 32)):
    import torch
    if not 1 <= len(hidden) <= 5 or any(type(width) is not int or not 1 <= width <= 2048 for width in hidden):
        raise ValueError("hidden layers require one to five widths between 1 and 2048")
    layers = []
    for width in hidden:
        layers.extend((torch.nn.Linear(dimension, width), torch.nn.ReLU()))
        dimension = width
    layers.append(torch.nn.Linear(dimension, 1))
    return torch.nn.Sequential(*layers)


def _logits(model, values, mean, std):
    import torch
    with torch.inference_mode():
        return model(torch.from_numpy(np.asarray((values-mean)/std, dtype=np.float32))).squeeze(-1).numpy()


def selected_success(scores, labels):
    return labels[np.arange(len(scores)), scores.argmax(axis=1)]


def save_training_state(path, model, optimizer, rng, epoch, best_state, best_score, best_epoch):
    """Retain the last optimizer and RNG state separately from selected inference weights."""
    import torch
    path = Path(path)
    temporary = path.with_suffix(".tmp")
    torch.save({"epoch": epoch, "model": model.state_dict(), "optimizer": optimizer.state_dict(),
                "numpy_rng": rng.bit_generator.state, "torch_rng": torch.get_rng_state(),
                "best_state": best_state, "best_validation_success": best_score, "best_epoch": best_epoch}, temporary)
    temporary.replace(path)


def _fit_calibration(top_scores, correct):
    import torch
    raw = torch.from_numpy(top_scores.astype(np.float32))
    targets = torch.from_numpy(correct.astype(np.float32))
    a = torch.tensor(0., requires_grad=True)
    b = torch.tensor(0., requires_grad=True)
    optimizer = torch.optim.Adam([a, b], lr=.03)
    for _ in range(500):
        optimizer.zero_grad()
        loss = torch.nn.functional.binary_cross_entropy_with_logits(torch.nn.functional.softplus(a)*raw+b, targets)
        loss.backward()
        optimizer.step()
    return {"scale": float(torch.nn.functional.softplus(a).detach()), "bias": float(b.detach()),
            "samples": len(correct), "success_rate": float(correct.mean())}


def train(args):
    import torch
    if args.epochs < 1:
        raise ValueError("epochs must be positive")
    hidden = getattr(args, "hidden", (64, 32))
    # Validate architecture before allocating an output directory.
    make_model(1, hidden)
    torch.set_num_threads(2)
    output = Path(args.output)
    output.mkdir(parents=True, exist_ok=False)
    splits = {key: load_split(args.dataset, key)[0] for key in ("train", "validation", "calibration")}
    require_disjoint(splits)
    results = {}
    for variant in ("lidar", "fusion"):
        torch.manual_seed(args.seed)
        rng = np.random.default_rng(args.seed)
        folder = output / variant
        folder.mkdir()
        values = inputs(splits["train"], variant)
        mean = values.mean(axis=(0, 1))
        std = np.maximum(values.std(axis=(0, 1)), .01)
        x = torch.from_numpy(((values-mean)/std).reshape(-1, len(mean)))
        y = torch.from_numpy(splits["train"]["labels"].astype(np.float32).reshape(-1, 1))
        positive = float(y.sum())
        if not 0 < positive < len(y):
            raise ValueError("training requires both matching and nonmatching candidates")
        model = make_model(len(mean), hidden)
        optimizer = torch.optim.AdamW(model.parameters(), lr=.001, weight_decay=.001)
        loss_fn = torch.nn.BCEWithLogitsLoss(pos_weight=torch.tensor([(len(y)-positive)/positive]))
        best_state, best_success, best_epoch = None, -1., None
        history = []
        started = time.perf_counter()
        val_inputs = inputs(splits["validation"], variant)
        for epoch in range(args.epochs):
            model.train()
            permutation = rng.permutation(len(x))
            total = 0.
            for first in range(0, len(x), 1024):
                batch = permutation[first:first+1024]
                optimizer.zero_grad()
                loss = loss_fn(model(x[batch]), y[batch])
                loss.backward()
                optimizer.step()
                total += float(loss.detach())*len(batch)
            model.train(False)
            scores = _logits(model, val_inputs, mean, std)
            success = float(selected_success(scores, splits["validation"]["labels"]).mean())
            row = {"variant": variant, "epoch": epoch+1, "loss": total/len(x), "validation_success": success,
                   "elapsed_seconds": time.perf_counter()-started}
            history.append(row)
            print(json.dumps(row), flush=True)
            with (folder/"metrics.jsonl").open("a") as stream:
                stream.write(json.dumps(row)+"\n")
            if success > best_success:
                best_state, best_success, best_epoch = copy.deepcopy(model.state_dict()), success, epoch+1
            if (epoch+1) % 25 == 0 or epoch+1 == args.epochs:
                save_training_state(folder/"last.pt", model, optimizer, rng, epoch+1,
                                    best_state, best_success, best_epoch)
        model.load_state_dict(best_state)
        model.train(False)
        scores = _logits(model, inputs(splits["calibration"], variant), mean, std)
        calibration = _fit_calibration(scores.max(axis=1), selected_success(scores, splits["calibration"]["labels"]))
        torch.save(best_state, folder / "weights.pt")
        np.savez(folder / "normalization.npz", mean=mean, std=std)
        info = {"schema": VERSION, "variant": variant, "dimension": len(mean), "hidden": list(hidden),
                "parameters": sum(p.numel() for p in model.parameters()), "seed": args.seed,
                "epochs": args.epochs, "best_epoch": best_epoch, "validation_success": best_success,
                "calibration": calibration, "dataset_manifest_sha256": sha(Path(args.dataset)/"manifest.json"),
                "weights_sha256": sha(folder/"weights.pt"), "normalization_sha256": sha(folder/"normalization.npz"),
                "source_sha256": sha(__file__), "torch_version": str(torch.__version__), "cpu_threads": 2,
                "training_seconds": time.perf_counter()-started,
                "training_rooms": sorted(map(str, np.unique(splits["train"]["room"]))),
                "camera_feature_names": CAMERA_FEATURE_NAMES if variant == "fusion" else [],
                "appearance_assumption": "Camera comparison requires candidate reference appearance, not only bare geometry."}
        save_json(folder/"model.json", info)
        save_json(folder/"history.json", history)
        results[variant] = info
    if "baselines" in splits["validation"] and "baselines" in splits["calibration"]:
        baseline_names = ["clipped_l1", "trimmed_l1_80pct", "inlier_fraction_20cm"]
        success = [float(selected_success(splits["validation"]["baselines"][:, :, i],
                                         splits["validation"]["labels"]).mean()) for i in range(3)]
        best = int(np.argmax(success))
        raw = splits["calibration"]["baselines"][:, :, best]
        results["geometry"] = {"name": baseline_names[best], "index": best, "validation_success": success,
                               "calibration": _fit_calibration(raw.max(axis=1), selected_success(raw, splits["calibration"]["labels"]))}
    save_json(output/"training.json", results)


def load_model(path):
    import torch
    torch.set_num_threads(2)
    path = Path(path)
    info = json.loads((path/"model.json").read_text())
    if info["schema"] != VERSION or sha(path/"weights.pt") != info["weights_sha256"] or sha(path/"normalization.npz") != info["normalization_sha256"]:
        raise ValueError("model checksum/schema mismatch")
    model = make_model(info["dimension"], info.get("hidden", (64, 32)))
    model.load_state_dict(torch.load(path/"weights.pt", map_location="cpu", weights_only=True))
    model.train(False)
    with np.load(path/"normalization.npz", allow_pickle=False) as normalization:
        mean, std = normalization["mean"], normalization["std"]
    return model, info, mean, std


def score(loaded_model, data):
    """Return candidate logits and calibrated selected-pose probabilities."""
    model, info, mean, std = loaded_model
    raw = _logits(model, inputs(data, info["variant"]), mean, std)
    cal = info["calibration"]
    confidence = 1/(1+np.exp(-np.clip(raw.max(axis=-1)*cal["scale"]+cal["bias"], -50, 50)))
    return raw, confidence


def _outcomes(scores, data):
    chosen = scores.argmax(axis=1)
    predicted = data["candidate_poses"][np.arange(len(chosen)), chosen]
    delta = predicted-data["truth"]
    position = np.linalg.norm(delta[:, :2], axis=1)
    yaw = np.abs((delta[:, 2]+np.pi) % (2*np.pi)-np.pi)
    success = (position <= POSITION_TOLERANCE) & (yaw <= YAW_TOLERANCE)
    return position, yaw, success


def summarize(scores, confidence, data, mask=None):
    if mask is None:
        mask = np.ones(len(scores), dtype=bool)
    position, yaw, success = (x[mask] for x in _outcomes(scores, data))
    probability = confidence[mask]
    high = probability >= .9
    return {"samples": len(position), "success_rate": float(success.mean()),
            "position_median_m": float(np.median(position)), "position_p95_m": float(np.quantile(position, .95)),
            "heading_median_deg": float(np.degrees(np.median(yaw))), "heading_p95_deg": float(np.degrees(np.quantile(yaw, .95))),
            "brier": float(np.mean((probability-success)**2)),
            "confidence_90_count": int(high.sum()), "confidence_90_coverage": float(high.mean()),
            "confidence_90_accuracy": float(success[high].mean()) if high.any() else None,
            "confident_wrong": int((high & ~success).sum())}


def paired_comparison(lidar_scores, lidar_confidence, fusion_scores, fusion_confidence, data, mask=None):
    if mask is None:
        mask = np.ones(len(lidar_scores), dtype=bool)
    a = _outcomes(lidar_scores, data)[2]
    b = _outcomes(fusion_scores, data)[2]
    return {"samples": int(mask.sum()), "fusion_success_delta": float((b[mask].astype(float)-a[mask]).mean()),
            "fusion_rescued": int((mask & ~a & b).sum()), "fusion_regressed": int((mask & a & ~b).sum()),
            "lidar_abstained_fusion_confident_correct": int((mask & (lidar_confidence < .9) & (fusion_confidence >= .9) & b).sum()),
            "lidar_abstained_fusion_confident_wrong": int((mask & (lidar_confidence < .9) & (fusion_confidence >= .9) & ~b).sum())}


def evaluate(args):
    if args.split in {"train", "validation", "calibration"}:
        raise ValueError("evaluation must use a held-out split")
    test, _ = load_split(args.dataset, args.split)
    original = {key: load_split(args.dataset, key)[0] for key in ("train", "validation", "calibration")}
    require_disjoint({**original, args.split: test})
    loaded = {variant: load_model(Path(args.model)/variant) for variant in ("lidar", "fusion")}
    expected_hash = sha(Path(args.dataset)/"manifest.json")
    for _, info, _, _ in loaded.values():
        if info["dataset_manifest_sha256"] != expected_hash:
            raise ValueError("evaluation dataset differs from frozen training manifest")
    scored = {variant: score(model, test) for variant, model in loaded.items()}
    training_info = json.loads((Path(args.model)/"training.json").read_text())
    if "geometry" in training_info and "baselines" in test:
        geom = training_info["geometry"]
        raw = test["baselines"][:, :, geom["index"]]
        cal = geom["calibration"]
        confidence = 1/(1+np.exp(-np.clip(raw.max(axis=1)*cal["scale"]+cal["bias"], -50, 50)))
        scored["geometry"] = raw, confidence
    output = {"schema": VERSION, "split": args.split, "dataset_manifest_sha256": expected_hash,
              "success_definition": {"position_m": POSITION_TOLERANCE, "heading_deg": 10.},
              "proposal_recall": float(test["labels"].any(axis=1).mean()), "models": {}, "paired": {},
              "limitations": ["Synthetic scenes and known rendered appearance; not physical robot validation.",
                              "Camera references require visual appearance beyond an untextured geometry map.",
                              "Confidence is calibrated on the calibration room distribution, not guaranteed for unseen rooms.",
                              "Desk/can variants reuse poses, so individual frames are not independent trials."]}
    room_masks = {str(room): test["room"] == room for room in np.unique(test["room"])}
    scenario_masks = {str(s): test["scenario"] == s for s in np.unique(test["scenario"])}
    combined_masks = {f"{room}/{scenario}": room_mask & scenario_mask
                      for room, room_mask in room_masks.items() for scenario, scenario_mask in scenario_masks.items()
                      if (room_mask & scenario_mask).any()}
    for variant, (raw, confidence) in scored.items():
        info = loaded[variant][1] if variant != "geometry" else {
            "parameters": 0, "best_epoch": None, "weights_sha256": None,
            "training_rooms": loaded["lidar"][1]["training_rooms"]}
        output["models"][variant] = {"parameters": info["parameters"], "best_epoch": info["best_epoch"],
                                    "weights_sha256": info["weights_sha256"], "training_rooms": info["training_rooms"],
                                    "overall": summarize(raw, confidence, test),
                                    "by_room": {key: summarize(raw, confidence, test, mask) for key, mask in room_masks.items()},
                                    "by_scenario": {key: summarize(raw, confidence, test, mask) for key, mask in scenario_masks.items()},
                                    "by_room_scenario": {key: summarize(raw, confidence, test, mask) for key, mask in combined_masks.items()}}
        unseen = ~np.isin(test["room"], info["training_rooms"])
        if unseen.any():
            output["models"][variant]["unseen_rooms"] = summarize(raw, confidence, test, unseen)
    if "geometry" in training_info:
        output["geometry_baseline"] = training_info["geometry"]
    a, ac = scored["lidar"]
    b, bc = scored["fusion"]
    output["paired"] = {"overall": paired_comparison(a, ac, b, bc, test),
                        "by_room_scenario": {key: paired_comparison(a, ac, b, bc, test, mask) for key, mask in combined_masks.items()}}
    groups = sorted(spatial_groups(test))
    delta = _outcomes(b, test)[2].astype(float)-_outcomes(a, test)[2].astype(float)
    group_values = [delta[(test["room"] == room) & (test["tile"] == tile).all(axis=1)] for room, *tile in groups]
    rng = np.random.default_rng(42)
    boot = [float(np.concatenate([group_values[i] for i in rng.integers(len(groups), size=len(groups))]).mean()) for _ in range(1000)]
    output["paired"]["spatial_groups"] = len(groups)
    output["paired"]["spatial_bootstrap_95pct_delta"] = np.quantile(boot, [.025, .975]).tolist()
    if "base_pose_id" in test:
        output["paired_scene_changes"] = {}
        for variant, (raw, _) in scored.items():
            success = _outcomes(raw, test)[2]
            changes = {}
            for room in room_masks:
                reference = {int(test["base_pose_id"][i]): i for i in range(len(success))
                             if test["room"][i] == room and test["scenario"][i] == "baseline"}
                for scenario in scenario_masks:
                    if scenario == "baseline":
                        continue
                    pairs = [(reference[int(test["base_pose_id"][i])], i) for i in range(len(success))
                             if test["room"][i] == room and test["scenario"][i] == scenario
                             and int(test["base_pose_id"][i]) in reference]
                    if pairs:
                        before, after = np.array(pairs).T
                        changes[f"{room}/{scenario}"] = {"pairs": len(pairs),
                            "success_delta_from_unchanged": float((success[after].astype(float)-success[before]).mean()),
                            "became_wrong": int((success[before] & ~success[after]).sum()),
                            "became_correct": int((~success[before] & success[after]).sum())}
            output["paired_scene_changes"][variant] = changes
    save_json(args.output, output)
    predictions = Path(args.output).with_suffix(".predictions.npz")
    if predictions.exists():
        raise FileExistsError(predictions)
    np.savez_compressed(predictions, lidar_logits=a, lidar_confidence=ac, fusion_logits=b,
                        fusion_confidence=bc, candidate_poses=test["candidate_poses"], truth=test["truth"],
                        room=test["room"], scenario=test["scenario"], tile=test["tile"])
    print(json.dumps({"report": str(args.output), "lidar": output["models"]["lidar"]["overall"],
                      "fusion": output["models"]["fusion"]["overall"], "paired": output["paired"]["overall"]}, indent=2))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="command", required=True)
    training = sub.add_parser("train")
    training.add_argument("--dataset", required=True)
    training.add_argument("--output", required=True)
    training.add_argument("--epochs", type=int, default=30)
    training.add_argument("--hidden", type=int, nargs="+", default=[64, 32], help="Hidden layer widths")
    training.add_argument("--seed", type=int, default=7)
    training.set_defaults(run=train)
    evaluation = sub.add_parser("evaluate")
    evaluation.add_argument("--dataset", required=True)
    evaluation.add_argument("--model", required=True)
    evaluation.add_argument("--output", required=True)
    evaluation.add_argument("--split", default="test")
    evaluation.set_defaults(run=evaluate)
    args = parser.parse_args()
    args.run(args)


if __name__ == "__main__":
    main()
