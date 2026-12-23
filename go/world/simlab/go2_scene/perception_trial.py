"""Run semantic inference on recorded SimLab RGB-D frames, in capture order."""
import argparse
import hashlib
import importlib
import io
import json
import math
import os
import tempfile
import time
from pathlib import Path

import numpy as np
from PIL import Image

from .perception_models import DETECTOR_MODEL, SEGMENTER_MODEL, load_models
from .perception_observations import Frame, ObjectMap, observe


def read_media(capture, source, key):
    data = (capture / source[key]).read_bytes()
    digest = hashlib.sha256(data).hexdigest()
    expected = source.get(key + "_sha256")
    if expected is not None and digest != expected:
        raise ValueError(f"{key} content differs from capture for {source['id']}")
    return io.BytesIO(data), digest


def run_trial(capture, output, models, labels, threshold=0.25):
    """Only RGB enters the models. Pose and aligned depth are used after inference."""
    capture, output = Path(capture).resolve(), Path(output).resolve()
    manifest = (capture / "frames.json").read_bytes()
    recording = json.loads(manifest)
    if recording.get("version") != 1 or not recording.get("frames"):
        raise ValueError("expected a version 1 capture with at least one frame")
    if not labels or not all(isinstance(s, str) and s.strip() for s in labels):
        raise ValueError("expected nonempty text prompts")
    if not 0 < threshold <= 1:
        raise ValueError("threshold must be in (0, 1]")
    if output.exists():
        raise FileExistsError(f"choose a new output directory: {output}")

    objects = ObjectMap()
    report = {"schema": "wendy.simlab.perception.v1", "origin": "simulated",
              "capture": os.path.relpath(capture, output),
              "capture_sha256": hashlib.sha256(manifest).hexdigest(),
              "models": models.provenance, "labels": list(labels),
              "threshold": threshold, "frames": []}
    last_time, seen_ids = -math.inf, set()
    output.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(dir=output.parent, prefix=".perception-") as temp:
        result = Path(temp) / "trial"
        (result / "masks").mkdir(parents=True)
        for i, source in enumerate(recording["frames"]):
            t = source["time_s"]
            if not math.isfinite(t) or t < 0 or t < last_time or source["id"] in seen_ids:
                raise ValueError("capture frame IDs must be unique and times monotonic")
            seen_ids.add(source["id"])
            last_time = t
            encoded, rgb_sha256 = read_media(capture, source, "rgb")
            with Image.open(encoded) as image:
                rgb = np.array(image.convert("RGB"))
            k = source["intrinsics"]
            if rgb.shape[:2] != (k["height"], k["width"]):
                raise ValueError(f"RGB dimensions differ from calibration for {source['id']}")
            depth = depth_sha256 = None
            if source.get("depth"):
                encoded, depth_sha256 = read_media(capture, source, "depth")
                depth = np.load(encoded, allow_pickle=False)
            frame = Frame(camera=source["camera"], captured_at_s=t, evidence=source["rgb"],
                          intrinsics=k, world_from_camera=source.get("world_from_camera"),
                          depth_m=depth)
            start = time.perf_counter()
            detections = models.infer(rgb, labels, threshold=threshold)
            latency = time.perf_counter() - start
            observations = []
            for j, d in enumerate(detections):
                obs = observe(frame, d.label, d.score, d.box_xyxy, d.mask)
                if d.mask is not None:
                    mask_path = f"masks/{i:04d}-{j:03d}.png"
                    Image.fromarray(np.asarray(d.mask, dtype=bool)).save(result / mask_path)
                    obs["mask"] = mask_path
                    obs["mask_sha256"] = hashlib.sha256((result / mask_path).read_bytes()).hexdigest()
                observations.append(obs)
            report["frames"].append({
                "id": source["id"], "camera": frame.camera, "time_s": t,
                "rgb": source["rgb"], "rgb_sha256": rgb_sha256, "depth_sha256": depth_sha256,
                "inference_s": latency,
                "observations": objects.update(observations),
            })
        report["objects"] = objects.snapshot(last_time)
        (result / "observations.json").write_text(json.dumps(report, indent=2, allow_nan=False) + "\n")
        result.rename(output)
    return report


def model_factory(path):
    if path is None:
        return load_models
    module, name = path.split(":", 1)
    return getattr(importlib.import_module(module), name)


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--capture", required=True, type=Path)
    p.add_argument("--out", required=True, type=Path)
    p.add_argument("--label", action="append", required=True)
    p.add_argument("--threshold", type=float, default=0.25)
    p.add_argument("--device", default="auto")
    p.add_argument("--detector", default=DETECTOR_MODEL)
    p.add_argument("--segmenter", default=SEGMENTER_MODEL)
    p.add_argument("--model-factory", help="Python module:callable implementing the model interface")
    args = p.parse_args()
    models = model_factory(args.model_factory)(args.detector, args.segmenter, args.device)
    report = run_trial(args.capture, args.out, models, args.label, args.threshold)
    print(f"{len(report['frames'])} frames, {len(report['objects'])} mapped objects: {args.out / 'observations.json'}")


if __name__ == "__main__":
    main()
