#!/usr/bin/env python3
"""Offline dense matching of proposed regions, retaining exact track associations."""
import argparse
from collections import Counter, defaultdict
import json
from pathlib import Path

import cv2
import numpy as np
import torch
from kornia.feature import LoFTR

p = argparse.ArgumentParser(description=__doc__)
p.add_argument("--regions", type=Path, required=True)
p.add_argument("--features", type=Path, required=True)
p.add_argument("--images", type=Path, required=True)
p.add_argument("--query", type=Path, required=True)
p.add_argument("--out", type=Path, required=True)
p.add_argument("--weights", choices=["outdoor", "indoor", "indoor_new"], default="outdoor")
p.add_argument("--square-crops", action="store_true", help="Diagnostic anisotropic crop normalization; not a metric warp")
a = p.parse_args()
torch.set_num_threads(6)
matcher = LoFTR(pretrained=a.weights).eval()
index = {r["name"]: r for r in json.loads((a.features / "index.json").read_text())}
query = cv2.imread(str(a.query), cv2.IMREAD_GRAYSCALE)
votes = defaultdict(Counter)
pair_results = []


def prepare(image, box):
    x0, y0, x1, y1 = box or [0, 0, image.shape[1], image.shape[0]]
    crop = image[y0:y1, x0:x1]
    if crop.size == 0:
        raise ValueError("empty proposed region")
    ratio = min(640 / max(crop.shape), 2.)
    width, height = [max(32, int(round(v * ratio / 8)) * 8) for v in (crop.shape[1], crop.shape[0])]
    if a.square_crops and box:
        width = height = 480
    resized = cv2.resize(crop, (width, height))
    tensor = torch.from_numpy(resized.astype(np.float32) / 255)[None, None]
    return tensor, np.array([crop.shape[1] / width, crop.shape[0] / height]), np.array([x0, y0])


for region in json.loads(a.regions.read_text()):
    name = region["frame"]
    ref = cv2.imread(str(a.images / name), cv2.IMREAD_GRAYSCALE)
    f0, scale0, offset0 = prepare(query, region.get("query_box"))
    f1, scale1, offset1 = prepare(ref, region.get("reference_box"))
    with torch.inference_mode():
        matched = matcher({"image0": f0, "image1": f1})
    keep = matched["confidence"].numpy() >= .6
    qxy = matched["keypoints0"].numpy()[keep] * scale0 + offset0
    rxy = matched["keypoints1"].numpy()[keep] * scale1 + offset1
    saved = np.load(a.features / index[name]["file"])
    attached = []
    for qpoint, rpoint in zip(qxy, rxy):
        distance = np.linalg.norm(saved["keys"][:, :2] - .5 - rpoint, axis=1)
        nearest = int(distance.argmin())
        if distance[nearest] <= 2.:
            pid = int(saved["point_ids"][nearest])
            key = tuple(np.round(qpoint / 2).astype(int))
            votes[key][pid] += 1
            attached.append({"query_pixel": (qpoint + .5).tolist(), "reference_pixel": (rpoint + .5).tolist(),
                             "point3D_id": pid, "track_distance_px": float(distance[nearest])})
    result = {"region": region, "confident_matches": len(qxy), "attached_tracks": len(attached), "matches": attached}
    pair_results.append(result)
    print(json.dumps({k: v for k, v in result.items() if k != "matches"}), flush=True)
    a.out.parent.mkdir(parents=True, exist_ok=True)
    (a.out.parent / (a.out.stem + '-progress.json')).write_text(json.dumps(pair_results))
landmarks = np.load(a.features / "landmarks.npz")
xyz = dict(zip(map(int, landmarks["ids"]), landmarks["xyz"]))
points = []
for key, counts in votes.items():
    best = counts.most_common()
    if len(best) > 1 and best[0][1] == best[1][1]:
        continue
    pid, count = best[0]
    points.append({"pixel": (np.array(key) * 2 + .5).tolist(), "xyz_unscaled": xyz[pid].tolist(),
                   "point3D_id": pid, "reference_views": count})
a.out.write_text(json.dumps({"method": f"LoFTR {a.weights} / proposed regions / confidence .6 / tracked point within 2px",
                             "square_crop_diagnostic": a.square_crops,
                             "pairs": pair_results, "correspondences": points,
                             "calibration_activated": False}, indent=2))
print(json.dumps({"correspondences": len(points)}))
