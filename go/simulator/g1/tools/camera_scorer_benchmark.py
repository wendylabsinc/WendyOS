"""Time frozen scorers from measured ranges/RGB through pose and confidence.

Reference rendering, model loading and disk I/O are offline setup. The timed
path includes the global bank search, feature extraction and neural scoring.
No fitting, threshold selection or model changes occur here.
"""

import argparse
import json
import os
from pathlib import Path
import platform
import subprocess
import sys
import time

import numpy as np
import PIL
import torch

from camera_scorer import (camera_descriptor, camera_features, load_model,
                           load_split, save_json, score, sha)
from lidar_scorer import TOP_K, features, propose


def infer(loaded, observed, rgb, bank):
    indices = propose(observed, bank["ranges"])
    lidar_features, _ = features(observed, bank["ranges"][indices])
    values = {"features": lidar_features[None]}
    if loaded[1]["variant"] == "fusion":
        descriptor = camera_descriptor(rgb)
        values["camera_features"] = camera_features(descriptor, bank["descriptors"][indices])[None]
    logits, confidence = score(loaded, values)
    chosen = int(logits[0].argmax())
    return bank["poses"][indices[chosen]].copy(), float(confidence[0]), indices, logits[0], values


def timings(values):
    values = np.asarray(values, dtype=np.float64)
    return {"mean_ms": float(values.mean()/1e6), "p50_ms": float(np.median(values)/1e6),
            "p95_ms": float(np.quantile(values, .95)/1e6), "total_s": float(values.sum()/1e9)}


def cpu_model():
    if platform.system() == "Darwin":
        return subprocess.check_output(["sysctl", "-n", "machdep.cpu.brand_string"], text=True).strip()
    path = Path("/proc/cpuinfo")
    if path.exists():
        for line in path.read_text().splitlines():
            if line.startswith("model name"):
                return line.split(":", 1)[1].strip()
    return platform.processor() or "unknown"


def benchmark(args):
    if args.warmup < 1:
        raise ValueError("warmup must be positive")
    torch.set_num_threads(2)
    root = Path(args.dataset)
    data, manifest = load_split(root, "test")
    manifest_hash = sha(root/"manifest.json")
    loaded = {variant: load_model(Path(args.model)/variant) for variant in ("lidar", "fusion")}
    for model in loaded.values():
        if model[1]["dataset_manifest_sha256"] != manifest_hash:
            raise ValueError("frozen model dataset manifest mismatch")
    banks, bank_receipts = {}, {}
    for room in sorted(set(data["room"].tolist())):
        info = manifest["rooms"][room]
        path = root/info["bank_file"]
        if sha(path) != info["bank_sha256"]:
            raise ValueError("reference bank checksum mismatch")
        with np.load(path, allow_pickle=False) as archive:
            banks[room] = {key: archive[key] for key in ("poses", "ranges", "descriptors")}
        bank = banks[room]
        if bank["poses"].shape != (len(bank["ranges"]), 3) or bank["ranges"].shape[1:] != (360,) or bank["descriptors"].shape != (len(bank["ranges"]), 320):
            raise ValueError("unexpected reference bank layout")
        if not all(np.isfinite(value).all() for value in bank.values()):
            raise ValueError("reference bank contains nonfinite values")
        bank_receipts[room] = {"sha256": info["bank_sha256"], "candidates": len(bank["poses"])}
    count = len(data["observed"])
    if data["observed"].shape != (count, 360) or data["images"].dtype != np.uint8 or data["images"].shape[0] != count:
        raise ValueError("unexpected measured sensor layout")
    # Frozen reference predictions validate the recomputed online path. Their
    # precomputed features never enter the timed inference function.
    reference = {}
    for variant, model in loaded.items():
        raw, confidence = score(model, data)
        chosen = raw.argmax(axis=1)
        reference[variant] = data["candidate_poses"][np.arange(count), chosen], confidence, raw
    order = np.random.default_rng(42).permutation(count)
    for variant, model in loaded.items():
        for index in order[:min(args.warmup, count)]:
            infer(model, data["observed"][index], data["images"][index], banks[str(data["room"][index])])
    recorded = {variant: {"cpu_ns": [], "wall_ns": [], "max_confidence_difference": 0.,
                          "max_logit_difference": 0., "logits_within_float32_tolerance": True,
                          "near_tie_pose_changes": []} for variant in loaded}
    print(json.dumps({"stage": "timing", "snapshots_per_variant": count, "cpu": cpu_model(),
                      "torch_threads": torch.get_num_threads()}), flush=True)
    for sequence, index in enumerate(order):
        # Alternate order to distribute cache/scheduling effects between heads.
        variants = ("lidar", "fusion") if sequence % 2 == 0 else ("fusion", "lidar")
        observed, rgb = data["observed"][index], data["images"][index]
        bank = banks[str(data["room"][index])]
        for variant in variants:
            wall_started = time.perf_counter_ns()
            cpu_started = time.process_time_ns()
            pose, confidence, indices, logits, values = infer(loaded[variant], observed, rgb, bank)
            cpu_ns = time.process_time_ns()-cpu_started
            wall_ns = time.perf_counter_ns()-wall_started
            reference_pose, reference_confidence, reference_logits = reference[variant]
            if not np.array_equal(indices, data["candidates"][index]):
                raise ValueError("online candidate indices differ from frozen evaluation")
            for name, value in values.items():
                if not np.array_equal(value[0], data[name][index]):
                    raise ValueError("online features differ from frozen evaluation")
            logit_difference = float(np.abs(logits-reference_logits[index]).max())
            difference = abs(confidence-float(reference_confidence[index]))
            record = recorded[variant]
            record["logits_within_float32_tolerance"] &= bool(np.allclose(logits, reference_logits[index], atol=1e-5, rtol=1e-5))
            record["max_logit_difference"] = max(record["max_logit_difference"], logit_difference)
            if not np.array_equal(pose, reference_pose[index]):
                gap = float(reference_logits[index].max()-reference_logits[index, logits.argmax()])
                record["near_tie_pose_changes"].append({"sample_index": int(index), "reference_score_gap": gap})
            record["max_confidence_difference"] = max(record["max_confidence_difference"], difference)
            record["cpu_ns"].append(cpu_ns)
            record["wall_ns"].append(wall_ns)
        if (sequence+1) % 400 == 0:
            print(json.dumps({"completed_per_variant": sequence+1, "total": count}), flush=True)
    results = {variant: {"samples": count, "parameters": loaded[variant][1]["parameters"],
                         "cpu": timings(record["cpu_ns"]), "wall": timings(record["wall_ns"]),
                         "maximum_confidence_difference_from_frozen_evaluation": record["max_confidence_difference"],
                         "maximum_logit_difference_from_frozen_evaluation": record["max_logit_difference"],
                         "logits_within_float32_tolerance": record["logits_within_float32_tolerance"],
                         "near_tie_pose_changes": record["near_tie_pose_changes"],
                         "cpu_ns": record["cpu_ns"], "wall_ns": record["wall_ns"]}
               for variant, record in recorded.items()}
    report = {
        "schema": "wendy.camera-scorer-timing.v1", "dataset_manifest_sha256": manifest_hash,
        "split_sha256": manifest["splits"]["test"]["sha256"], "banks": bank_receipts,
        "models": {variant: {"weights_sha256": model[1]["weights_sha256"],
                             "normalization_sha256": model[1]["normalization_sha256"]}
                   for variant, model in loaded.items()},
        "host": {"cpu_model": cpu_model(), "platform": platform.platform(), "machine": platform.machine(),
                 "logical_cpus": os.cpu_count(), "python": platform.python_version(), "executable": sys.executable,
                 "numpy": np.__version__, "pillow": PIL.__version__, "torch": str(torch.__version__),
                 "torch_intraop_threads": torch.get_num_threads(), "torch_interop_threads": torch.get_num_interop_threads()},
        "measurement": {"cpu": "time.process_time_ns, user+system CPU across this process's threads",
                        "wall": "time.perf_counter_ns elapsed latency", "warmup_per_variant": min(args.warmup, count),
                        "shortlist": TOP_K, "image_shape": list(data["images"].shape[1:]),
                        "sample_indices_in_timing_order": order.tolist(),
                        "included": ["Global bank candidate search from observed 360 ranges", "LiDAR comparison features",
                                     "RGB descriptor and camera comparison features for fusion", "Normalization, neural scoring, pose selection and calibrated confidence"],
                        "excluded": ["Disk I/O and model/bank loading", "Sensor acquisition and transport", "Offline reference rendering", "Initialization and warmup"],
                        "verification": "Candidate indices/features match exactly; logits checked at atol=1e-5, rtol=1e-5; selected-pose changes and confidence differences are listed; checks occur outside timing"},
        "sources_sha256": {name: sha(Path(__file__).parent/name) for name in
                           ("camera_scorer_benchmark.py", "camera_scorer.py", "lidar_scorer.py")},
        "results": results,
        "limitations": ["This host's warmed Python/NumPy/PyTorch CPU implementation; robot hardware may differ.",
                        "A known room's rendered reference bank is already resident in memory.",
                        "Camera processing uses the current 8x8 appearance descriptor, not a neural image encoder."]}
    save_json(args.output, report)
    print(json.dumps({variant: {"cpu": result["cpu"], "wall": result["wall"]} for variant, result in results.items()}, indent=2))


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--dataset", required=True)
    parser.add_argument("--model", required=True)
    parser.add_argument("--output", required=True)
    parser.add_argument("--warmup", type=int, default=32)
    benchmark(parser.parse_args())
