"""Evaluate frozen camera/LiDAR heads on previously unseen room geometries.

Weights, normalization, geometry baseline selection and confidence calibration
come from the original training run. External labels only measure performance.
"""

import argparse
import hashlib
import json
from pathlib import Path

import numpy as np

try:
    from . import camera_scorer as scorer
except ImportError:
    import camera_scorer as scorer

DATASET_SCHEMA = "wendy.camera-external-dataset.v1"
REPORT_SCHEMA = "wendy.camera-external-evaluation.v1"
BASELINES = ("clipped_l1", "trimmed_l1_80pct", "inlier_fraction_20cm")


def _read_manifest(root):
    raw = (root / "manifest.json").read_bytes()
    manifest = json.loads(raw)
    if not manifest.get("complete"):
        raise ValueError("dataset is incomplete")
    return manifest, raw, hashlib.sha256(raw).hexdigest()


def _verified_file(root, filename, digest):
    relative = Path(filename)
    if relative.is_absolute() or ".." in relative.parts:
        raise ValueError("dataset artifact must remain inside dataset")
    path = root / relative
    if not path.resolve().is_relative_to(root.resolve()):
        raise ValueError("dataset artifact must remain inside dataset")
    if scorer.sha(path) != digest:
        raise ValueError(f"dataset checksum mismatch: {filename}")
    return path


def _rooms(root, manifest):
    rooms = manifest.get("rooms")
    if not isinstance(rooms, dict) or not rooms:
        raise ValueError("dataset requires room geometry metadata")
    result = {}
    for room, entry in rooms.items():
        path = _verified_file(root, entry["geometry_file"], entry["geometry_sha256"])
        geometry = json.loads(path.read_bytes())
        canonical = json.dumps(geometry, sort_keys=True, separators=(",", ":"), allow_nan=False).encode()
        result[room] = {"geometry_sha256": entry["geometry_sha256"],
                        "canonical_geometry_sha256": hashlib.sha256(canonical).hexdigest()}
        if "source_name" in entry:
            result[room]["source_name"] = entry["source_name"]
        if "bank_file" in entry or "bank_sha256" in entry:
            _verified_file(root, entry["bank_file"], entry["bank_sha256"])
            result[room]["bank_sha256"] = entry["bank_sha256"]
    return result


def _calibration(calibration):
    values = np.asarray([calibration["scale"], calibration["bias"]], dtype=float)
    if not np.isfinite(values).all() or values[0] <= 0:
        raise ValueError("invalid frozen confidence calibration")


def evaluate(args):
    training_root, root, model_root = map(Path, (args.training_dataset, args.dataset, args.model))
    output = Path(args.output)
    predictions_path = output.with_suffix(".predictions.npz")
    snapshot_path = output.with_suffix(".external-manifest.json")
    for path in (output, predictions_path, snapshot_path):
        if path.exists():
            raise FileExistsError(path)

    original, _, original_digest = _read_manifest(training_root)
    external, manifest_bytes, external_digest = _read_manifest(root)
    if external.get("schema") != DATASET_SCHEMA or set(external.get("splits", {})) != {"test"}:
        raise ValueError("external dataset must contain only an external test split")
    if not {"train", "validation", "calibration"}.issubset(original.get("splits", {})):
        raise ValueError("original dataset must identify train, validation and calibration splits")
    for entry in original["splits"].values():
        _verified_file(training_root, entry["file"], entry["sha256"])
    original_rooms, external_rooms = _rooms(training_root, original), _rooms(root, external)
    if set(original_rooms) & set(external_rooms):
        raise ValueError("external room IDs overlap original dataset")
    for fingerprint in ("geometry_sha256", "canonical_geometry_sha256"):
        old = {room[fingerprint] for room in original_rooms.values()}
        if any(room[fingerprint] in old for room in external_rooms.values()):
            raise ValueError("external geometry duplicates original dataset")

    loaded = {variant: scorer.load_model(model_root / variant) for variant in ("lidar", "fusion")}
    training_path = model_root / "training.json"
    training_bytes = training_path.read_bytes()
    training_info = json.loads(training_bytes)
    scorer_digest = scorer.sha(scorer.__file__)
    for variant, (_, info, mean, std) in loaded.items():
        if info["dataset_manifest_sha256"] != original_digest:
            raise ValueError("frozen model differs from original training manifest")
        if info["variant"] != variant or info["source_sha256"] != scorer_digest:
            raise ValueError("frozen scorer variant/source mismatch")
        if training_info.get(variant) != info:
            raise ValueError("training metadata differs from frozen model metadata")
        dimension = 36 if variant == "lidar" else 64
        if info["dimension"] != dimension or mean.shape != (dimension,) or std.shape != (dimension,):
            raise ValueError("invalid frozen feature normalization shape")
        if not np.isfinite(mean).all() or not np.isfinite(std).all() or (std <= 0).any():
            raise ValueError("invalid frozen feature normalization")
        if not set(info["training_rooms"]).issubset(original_rooms):
            raise ValueError("frozen training room absent from original manifest")
        _calibration(info["calibration"])
    geometry = training_info.get("geometry")
    if not geometry or type(geometry.get("index")) is not int or not 0 <= geometry["index"] < len(BASELINES):
        raise ValueError("model requires a frozen validation-selected geometry baseline")
    if geometry.get("name") != BASELINES[geometry["index"]]:
        raise ValueError("frozen geometry baseline name/index mismatch")
    _calibration(geometry["calibration"])

    test, loaded_manifest = scorer.load_split(root, "test")
    if loaded_manifest != external:
        raise ValueError("external manifest changed during evaluation")
    if not set(test["room"]).issubset(external_rooms):
        raise ValueError("external sample room missing geometry metadata")
    n, k = test["labels"].shape
    if "grid_has_match" in test:
        grid = test["grid_has_match"]
        if grid.shape != (n,) or grid.dtype.kind != "b" or (test["labels"].any(axis=1) & ~grid).any():
            raise ValueError("invalid full-grid candidate coverage")
    if "baselines" not in test or test["baselines"].shape != (n, k, len(BASELINES)) or not np.isfinite(test["baselines"]).all():
        raise ValueError("external dataset requires three finite geometry baseline scores")
    scored = {variant: scorer.score(model, test) for variant, model in loaded.items()}
    raw = test["baselines"][:, :, geometry["index"]]
    cal = geometry["calibration"]
    confidence = 1 / (1 + np.exp(-np.clip(raw.max(axis=1) * cal["scale"] + cal["bias"], -50, 50)))
    scored["geometry"] = raw, confidence

    room_masks = {str(room): test["room"] == room for room in np.unique(test["room"])}
    scenario_masks = {str(s): test["scenario"] == s for s in np.unique(test["scenario"])}
    combined_masks = {f"{room}/{scenario}": a & b for room, a in room_masks.items()
                      for scenario, b in scenario_masks.items() if (a & b).any()}
    report = {
        "schema": REPORT_SCHEMA, "split": "test", "selection_policy": "Frozen before external evaluation; no fitting or test selection.",
        "success_definition": {"position_m": scorer.POSITION_TOLERANCE, "heading_deg": 10.},
        "proposal_recall": float(test["labels"].any(axis=1).mean()),
        "proposal_recall_by_room": {room: float(test["labels"][mask].any(axis=1).mean()) for room, mask in room_masks.items()},
        "rooms": {room: {"source_name": external_rooms[room].get("source_name", room),
                         "samples": int(mask.sum()),
                         "proposal_recall": float(test["labels"][mask].any(axis=1).mean())}
                  for room, mask in room_masks.items()},
        "geometry_baseline": geometry, "models": {},
        "provenance": {
            "training_dataset_manifest_sha256": original_digest,
            "external_dataset_manifest_sha256": external_digest,
            "external_test_sha256": external["splits"]["test"]["sha256"],
            "training_metadata_sha256": hashlib.sha256(training_bytes).hexdigest(),
            "scorer_source_sha256": scorer_digest, "evaluator_source_sha256": scorer.sha(__file__),
            "original_rooms": original_rooms, "external_rooms": external_rooms,
            "external_manifest_snapshot": snapshot_path.name,
            "distinct_physical_rooms_declared": external.get("distinct_physical_rooms_declared", False),
        },
        "limitations": [
            "Confidence calibration is frozen from the original room distribution; probabilities may be unreliable in new rooms.",
            "Synthetic observations rendered from imported room scans do not establish physical capture or robot performance.",
            "Camera comparisons require known reference appearance in addition to geometry. Imported scan materials may be synthetic approximations.",
            "The scorer can only select candidates in the shared LiDAR shortlist; proposal recall bounds attainable success.",
            "Frames and repeated scenarios within a room are correlated; this is not a room-population generalization estimate.",
        ],
    }
    predictions = {key: test[key] for key in ("candidate_poses", "truth", "room", "scenario", "tile")}
    if "grid_has_match" in test:
        grid = test["grid_has_match"]
        shortlist = test["labels"].any(axis=1)
        report["grid_coverage"] = float(grid.mean())
        report["grid_coverage_by_room"] = {room: float(grid[mask].mean()) for room, mask in room_masks.items()}
        for room, mask in room_masks.items():
            report["rooms"][room].update({"grid_coverage": float(grid[mask].mean()),
                "shortlist_misses_with_grid_match": int((mask & grid & ~shortlist).sum()),
                "shortlist_recall_given_grid_match": float(shortlist[mask & grid].mean()) if (mask & grid).any() else None})
        predictions["grid_has_match"] = grid
    for key in ("base_pose_id", "simulation_ns", "host_unix_ns", "world_sha256"):
        if key in test:
            if test[key].shape != (n,):
                raise ValueError(f"invalid optional sample metadata: {key}")
            predictions[key] = test[key]
    for variant, (raw, confidence) in scored.items():
        if not np.isfinite(raw).all() or not np.isfinite(confidence).all():
            raise ValueError("non-finite model prediction")
        info = loaded[variant][1] if variant != "geometry" else {}
        report["models"][variant] = {
            "parameters": info.get("parameters", 0), "weights_sha256": info.get("weights_sha256"),
            "normalization_sha256": info.get("normalization_sha256"),
            "model_metadata_sha256": scorer.sha(model_root / variant / "model.json") if info else None,
            "training_rooms": info.get("training_rooms", loaded["lidar"][1]["training_rooms"]),
            "overall": scorer.summarize(raw, confidence, test),
            "by_room": {room: scorer.summarize(raw, confidence, test, mask) for room, mask in room_masks.items()},
            "by_scenario": {s: scorer.summarize(raw, confidence, test, mask) for s, mask in scenario_masks.items()},
            "by_room_scenario": {s: scorer.summarize(raw, confidence, test, mask) for s, mask in combined_masks.items()},
        }
        chosen = raw.argmax(axis=1)
        predictions.update({f"{variant}_logits": raw, f"{variant}_confidence": confidence,
                            f"{variant}_candidate_index": chosen,
                            f"{variant}_predicted_pose": test["candidate_poses"][np.arange(n), chosen]})
    a, ac = scored["lidar"]
    b, bc = scored["fusion"]
    report["paired"] = {"overall": scorer.paired_comparison(a, ac, b, bc, test),
                        "by_room": {room: scorer.paired_comparison(a, ac, b, bc, test, mask) for room, mask in room_masks.items()}}
    for path, digest in ((training_root / "manifest.json", original_digest), (root / "manifest.json", external_digest),
                         (training_path, report["provenance"]["training_metadata_sha256"])):
        if scorer.sha(path) != digest:
            raise ValueError("provenance changed during evaluation")
    report_bytes = (json.dumps(report, indent=2, allow_nan=False) + "\n").encode()
    with predictions_path.open("xb") as stream:
        np.savez_compressed(stream, **predictions)
    with snapshot_path.open("xb") as stream:
        stream.write(manifest_bytes)
    with output.open("xb") as stream:
        stream.write(report_bytes)
    print(json.dumps({"report": str(output), "proposal_recall": report["proposal_recall"],
                      **{variant: entry["overall"] for variant, entry in report["models"].items()}}, indent=2))
    return report


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--training-dataset", required=True)
    parser.add_argument("--dataset", required=True)
    parser.add_argument("--model", required=True)
    parser.add_argument("--output", required=True)
    evaluate(parser.parse_args())


if __name__ == "__main__":
    main()
