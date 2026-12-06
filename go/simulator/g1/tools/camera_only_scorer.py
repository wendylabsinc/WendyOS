"""Train a camera-only pose candidate scorer from paired simulated captures.

Both global retrieval and the learned head use RGB alone. Ground-truth poses
only create labels and evaluation metrics. Reference appearance and a known
camera configuration are required; this is a gateway experiment, not ESP firmware.
"""

import argparse
import copy
import json
from pathlib import Path
import platform
import time

import numpy as np
import torch

from camera_scorer import (CAMERA_FEATURE_NAMES, DESCRIPTOR_SIZE, _fit_calibration,
                           _logits, _pose_success, camera_descriptor, camera_features,
                           make_model, require_disjoint, save_json, save_training_state, sha, summarize)

VERSION = "wendy.camera-only-localization.v1"
TOP_K = 32


def propose_camera(descriptor, references, count=TOP_K):
    """Search the whole known-room appearance bank, with no LiDAR shortlist."""
    descriptor = np.asarray(descriptor, dtype=np.float32)
    references = np.asarray(references, dtype=np.float32)
    if (descriptor.shape != (DESCRIPTOR_SIZE,) or references.ndim != 2
            or references.shape[1] != DESCRIPTOR_SIZE or type(count) is not int
            or not 1 <= count <= len(references) or not np.isfinite(descriptor).all()
            or not np.isfinite(references).all()):
        raise ValueError("invalid camera descriptor bank or candidate count")
    # Equal weight per descriptor component. Stable sorting makes ties reproducible.
    distance = np.mean((references-descriptor)**2, axis=1)
    return np.argsort(distance, kind="stable")[:count]


def image_candidates(rgb, bank):
    descriptor = camera_descriptor(rgb)
    indices = propose_camera(descriptor, bank["descriptors"])
    values = camera_features(descriptor, bank["descriptors"][indices])
    return indices, values


def checked_file(root, entry, name="file", checksum="sha256"):
    relative = Path(entry[name])
    if relative.is_absolute() or ".." in relative.parts:
        raise ValueError("artifact must remain inside dataset")
    path = root / relative
    if sha(path) != entry[checksum]:
        raise ValueError("dataset checksum mismatch")
    return path


def load_captures(root, split):
    """Read only RGB, map identity and labeling metadata from the source archive."""
    root = Path(root)
    manifest = json.loads((root/"manifest.json").read_text())
    if manifest.get("schema") != "wendy.camera-scorer-dataset.v1" or not manifest.get("complete"):
        raise ValueError("expected a complete paired simulation dataset")
    path = checked_file(root, manifest["splits"][split])
    with np.load(path, allow_pickle=False) as archive:
        data = {key: archive[key] for key in ("images", "truth", "room", "tile", "scenario", "base_pose_id")}
    n = len(data["images"])
    if (not n or data["images"].dtype != np.uint8 or data["images"].ndim != 4
            or data["images"].shape[-1] != 3 or min(data["images"].shape[1:3]) < 8
            or data["truth"].shape != (n, 3) or not np.isfinite(data["truth"]).all()
            or data["tile"].shape != (n, 2)):
        raise ValueError("invalid image captures or label geometry")
    for key in ("room", "scenario", "base_pose_id"):
        if data[key].shape != (n,):
            raise ValueError("invalid capture metadata")
    banks = {}
    for room in np.unique(data["room"]):
        path = checked_file(root, manifest["rooms"][str(room)], "bank_file", "bank_sha256")
        with np.load(path, allow_pickle=False) as archive:
            bank = {key: archive[key] for key in ("descriptors", "poses")}
        if (bank["descriptors"].shape != (len(bank["poses"]), DESCRIPTOR_SIZE)
                or bank["poses"].shape[1:] != (3,) or len(bank["poses"]) < TOP_K
                or not all(np.isfinite(value).all() for value in bank.values())):
            raise ValueError("invalid known-room appearance bank")
        banks[str(room)] = bank
    return data, banks


def examples(captures, banks):
    features, indices, poses = [], [], []
    for image, room in zip(captures["images"], captures["room"]):
        bank = banks[str(room)]
        selected, values = image_candidates(image, bank)
        features.append(values)
        indices.append(selected)
        poses.append(bank["poses"][selected])
    result = {key: captures[key] for key in ("truth", "room", "tile", "scenario", "base_pose_id")}
    result.update(features=np.asarray(features, dtype=np.float32), candidates=np.asarray(indices),
                  candidate_poses=np.asarray(poses, dtype=np.float32))
    result["labels"] = _pose_success(result["candidate_poses"], result["truth"])
    return result


def train(args):
    if args.epochs < 1:
        raise ValueError("epochs must be positive")
    hidden = getattr(args, "hidden", (64, 32))
    make_model(1, hidden)
    torch.set_num_threads(2)
    torch.manual_seed(args.seed)
    rng = np.random.default_rng(args.seed)
    output = Path(args.output)
    output.mkdir(parents=True, exist_ok=False)
    started = time.perf_counter()
    splits, receipts = {}, {}
    for split in ("train", "validation", "calibration"):
        captures, banks = load_captures(args.dataset, split)
        splits[split] = examples(captures, banks)
        filename = split + ".npz"
        np.savez_compressed(output/filename, **splits[split])
        receipts[split] = {"file": filename, "sha256": sha(output/filename),
                           "samples": len(captures["images"]),
                           "proposal_recall": float(splits[split]["labels"].any(axis=1).mean())}
        print(json.dumps({"stage": "camera_candidates", "split": split, **receipts[split]}), flush=True)
    require_disjoint(splits)
    values = splits["train"]["features"]
    mean = values.mean(axis=(0, 1))
    std = np.maximum(values.std(axis=(0, 1)), .01)
    x = torch.from_numpy(((values-mean)/std).reshape(-1, len(mean)))
    y = torch.from_numpy(splits["train"]["labels"].astype(np.float32).reshape(-1, 1))
    positive = float(y.sum())
    if not 0 < positive < len(y):
        raise ValueError("training requires matching and nonmatching camera candidates")
    model = make_model(len(mean), hidden)
    optimizer = torch.optim.AdamW(model.parameters(), lr=.001, weight_decay=.001)
    loss_fn = torch.nn.BCEWithLogitsLoss(pos_weight=torch.tensor([(len(y)-positive)/positive]))
    best, best_score, best_epoch, history = None, -1., None, []
    for epoch in range(args.epochs):
        model.train()
        order = rng.permutation(len(x))
        total = 0.
        for offset in range(0, len(x), 1024):
            batch = order[offset:offset+1024]
            optimizer.zero_grad()
            loss = loss_fn(model(x[batch]), y[batch])
            loss.backward()
            optimizer.step()
            total += float(loss.detach())*len(batch)
        model.train(False)
        raw = _logits(model, splits["validation"]["features"], mean, std)
        correct = splits["validation"]["labels"][np.arange(len(raw)), raw.argmax(axis=1)]
        success = float(correct.mean())
        row = {"epoch": epoch+1, "loss": total/len(x), "validation_success": success,
               "elapsed_seconds": time.perf_counter()-started}
        history.append(row)
        print(json.dumps(row), flush=True)
        with (output/"metrics.jsonl").open("a") as stream:
            stream.write(json.dumps(row)+"\n")
        if success > best_score:
            best, best_score, best_epoch = copy.deepcopy(model.state_dict()), success, epoch+1
        if (epoch+1) % 25 == 0 or epoch+1 == args.epochs:
            save_training_state(output/"last.pt", model, optimizer, rng, epoch+1, best, best_score, best_epoch)
    model.load_state_dict(best)
    raw = _logits(model, splits["calibration"]["features"], mean, std)
    correct = splits["calibration"]["labels"][np.arange(len(raw)), raw.argmax(axis=1)]
    calibration = _fit_calibration(raw.max(axis=1), correct)
    torch.save(best, output/"weights.pt")
    np.savez(output/"normalization.npz", mean=mean, std=std)
    info = {"schema": VERSION, "variant": "camera", "parameters": sum(p.numel() for p in model.parameters()),
            "dimension": len(mean), "hidden": list(hidden), "seed": args.seed, "epochs": args.epochs, "best_epoch": best_epoch,
            "validation_success": best_score, "calibration": calibration, "splits": receipts,
            "dataset_manifest_sha256": sha(Path(args.dataset)/"manifest.json"),
            "weights_sha256": sha(output/"weights.pt"), "normalization_sha256": sha(output/"normalization.npz"),
            "source_sha256": sha(__file__), "shared_source_sha256": sha(Path(__file__).with_name("camera_scorer.py")),
            "torch_version": str(torch.__version__), "cpu_threads": 2,
            "training_seconds": time.perf_counter()-started, "feature_names": list(CAMERA_FEATURE_NAMES),
            "training_rooms": sorted(map(str, np.unique(splits["train"]["room"]))),
            "proposal": "Global appearance descriptor MSE, stable top 32; no LiDAR or query pose input",
            "scope": "Known room, reference appearance and camera configuration; synthetic gateway experiment"}
    save_json(output/"model.json", info)
    save_json(output/"history.json", history)
    print(json.dumps({"stage": "trained", "parameters": info["parameters"], "output": str(output)}), flush=True)


def load_model(path):
    torch.set_num_threads(2)
    path = Path(path)
    info = json.loads((path/"model.json").read_text())
    if (info["schema"] != VERSION or info["dimension"] != len(CAMERA_FEATURE_NAMES)
            or sha(path/"weights.pt") != info["weights_sha256"]
            or sha(path/"normalization.npz") != info["normalization_sha256"]):
        raise ValueError("camera model checksum/schema mismatch")
    model = make_model(info["dimension"], info.get("hidden", (64, 32)))
    model.load_state_dict(torch.load(path/"weights.pt", map_location="cpu", weights_only=True))
    model.train(False)
    with np.load(path/"normalization.npz", allow_pickle=False) as archive:
        mean, std = archive["mean"], archive["std"]
    return model, info, mean, std


def score(loaded, values):
    model, info, mean, std = loaded
    raw = _logits(model, values, mean, std)
    cal = info["calibration"]
    confidence = 1/(1+np.exp(-np.clip(raw.max(axis=-1)*cal["scale"]+cal["bias"], -50, 50)))
    return raw, confidence


def infer(loaded, rgb, bank):
    """Image-only online path; returns a pose hypothesis, not a motion command."""
    indices, values = image_candidates(rgb, bank)
    raw, confidence = score(loaded, values[None])
    return bank["poses"][indices[raw[0].argmax()]], float(confidence[0]), indices, raw[0]


def evaluate(args):
    loaded = load_model(args.model)
    manifest_hash = sha(Path(args.dataset)/"manifest.json")
    if loaded[1]["dataset_manifest_sha256"] != manifest_hash:
        raise ValueError("evaluation dataset differs from frozen training manifest")
    captures, banks = load_captures(args.dataset, "test")
    data = examples(captures, banks)
    previous = {}
    for split, entry in loaded[1]["splits"].items():
        path = checked_file(Path(args.model), entry)
        with np.load(path, allow_pickle=False) as archive:
            previous[split] = {key: archive[key] for key in ("room", "tile")}
    require_disjoint({**previous, "test": data})
    raw, confidence = score(loaded, data["features"])
    # The unlearned appearance comparator uses the identical image-only proposals.
    baseline = np.tile(-np.arange(TOP_K, dtype=np.float32), (len(raw), 1))
    room_masks = {str(room): data["room"] == room for room in np.unique(data["room"])}
    masks = {f"{room}/{scenario}": mask & (data["scenario"] == scenario)
             for room, mask in room_masks.items() for scenario in np.unique(data["scenario"])}
    unseen = ~np.isin(data["room"], loaded[1]["training_rooms"])
    report = {"schema": VERSION, "dataset_manifest_sha256": manifest_hash,
              "weights_sha256": loaded[1]["weights_sha256"], "parameters": loaded[1]["parameters"],
              "success_definition": {"position_m": .30, "heading_deg": 10.},
              "proposal_recall": float(data["labels"].any(axis=1).mean()),
              "overall": summarize(raw, confidence, data),
              "by_room": {key: summarize(raw, confidence, data, mask) for key, mask in room_masks.items()},
              "by_room_scenario": {key: summarize(raw, confidence, data, mask) for key, mask in masks.items() if mask.any()},
              "unlearned_image_baseline": {"overall": summarize(baseline, np.zeros(len(raw)), data)},
              "limitations": ["Stationary simulated captures; not tested on a physical Sense camera.",
                              "Known room, reference appearance and camera configuration are required.",
                              "Confidence is calibrated only on the training room's simulation distribution.",
                              "Runs on the gateway CPU; no ESP32 firmware or on-device memory/speed validation.",
                              "The learned head scores fixed image features; it is not an end-to-end image encoder.",
                              "Scene changes reuse poses, so frames are not independent trials."]}
    if unseen.any():
        report["unseen_rooms"] = summarize(raw, confidence, data, unseen)
    # Recompute the complete online path; disk I/O, acquisition and transport excluded.
    order = np.random.default_rng(42).permutation(len(raw))
    for i in order[:min(32, len(raw))]:
        infer(loaded, captures["images"][i], banks[str(data["room"][i])])
    elapsed, cpu, max_difference, near_ties = [], [], 0., []
    for i in order:
        begin, cpu_begin = time.perf_counter_ns(), time.process_time_ns()
        pose, probability, indices, logits = infer(loaded, captures["images"][i], banks[str(data["room"][i])])
        cpu.append(time.process_time_ns()-cpu_begin)
        elapsed.append(time.perf_counter_ns()-begin)
        if not np.array_equal(indices, data["candidates"][i]) or not np.allclose(logits, raw[i], atol=1e-5, rtol=1e-5):
            raise ValueError("online image-only inference differs from frozen evaluation")
        selected_pose = data["candidate_poses"][i, raw[i].argmax()]
        if not np.array_equal(pose, selected_pose):
            near_ties.append(int(i))
        max_difference = max(max_difference, abs(probability-float(confidence[i])))
    report["timing"] = {"samples": len(elapsed), "platform": platform.platform(), "cpu_threads": 2,
                         "latency_median_ms": float(np.median(elapsed)/1e6),
                         "latency_p95_ms": float(np.quantile(elapsed, .95)/1e6),
                         "cpu_median_ms": float(np.median(cpu)/1e6),
                         "maximum_confidence_difference": max_difference, "near_tie_pose_changes": near_ties,
                         "includes": "RGB descriptor, global appearance retrieval, comparison features and neural scoring",
                         "excludes": "Acquisition, transport, disk I/O, model/bank loading and reference rendering"}
    save_json(args.output, report)
    np.savez_compressed(Path(args.output).with_suffix(".predictions.npz"), logits=raw, confidence=confidence,
                        candidate_poses=data["candidate_poses"], truth=data["truth"], room=data["room"],
                        scenario=data["scenario"], tile=data["tile"])
    print(json.dumps({"report": str(args.output), "overall": report["overall"], "timing": report["timing"]}, indent=2))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="command", required=True)
    for name, run in (("train", train), ("evaluate", evaluate)):
        command = sub.add_parser(name)
        command.add_argument("--dataset", required=True)
        command.add_argument("--output", required=True)
        command.set_defaults(run=run)
        if name == "train":
            command.add_argument("--epochs", type=int, default=30)
            command.add_argument("--hidden", type=int, nargs="+", default=[64, 32], help="Hidden layer widths")
            command.add_argument("--seed", type=int, default=7)
        else:
            command.add_argument("--model", required=True)
    args = parser.parse_args()
    args.run(args)


if __name__ == "__main__":
    main()
