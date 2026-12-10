#!/usr/bin/env python3
"""Match exported, tracked RootSIFT features without changing their 3D identity."""
import argparse
from collections import Counter, defaultdict
import json
from pathlib import Path

import cv2
import numpy as np
import torch
from lightglue import LightGlue

p = argparse.ArgumentParser(description=__doc__)
p.add_argument("features", type=Path)
p.add_argument("output", type=Path)
a = p.parse_args()
torch.set_num_threads(6)
index = json.loads((a.features / "index.json").read_text())
query = next(x for x in index if x["name"] == "fixed-camera.jpg")
matcher = LightGlue(features="sift").eval()


def features(record):
    data = np.load(a.features / record["file"])
    k = data["keys"]
    # COLMAP stores a 2x2 affine frame. The scale is sqrt(det(A)).
    scale = np.sqrt(np.abs(k[:, 2] * k[:, 5] - k[:, 3] * k[:, 4]))
    angle = np.arctan2(k[:, 4], k[:, 2])
    desc = data["descriptors"].astype(np.float32)
    desc /= np.maximum(np.linalg.norm(desc, axis=1, keepdims=True), 1e-8)
    arrays = {"keypoints": k[:, :2] - .5, "descriptors": desc, "scales": scale,
              "oris": angle, "image_size": data["size"].astype(np.float32)}
    return data, {name: torch.from_numpy(np.ascontiguousarray(value))[None] for name, value in arrays.items()}


q, fq = features(query)
votes = defaultdict(Counter)
results = []
for record in index:
    if record == query:
        continue
    ref, fr = features(record)
    with torch.inference_mode():
        out = matcher({"image0": fq, "image1": fr})
    pairs = out["matches"][0].numpy()
    inliers = np.zeros(len(pairs), dtype=bool)
    if len(pairs) >= 8:
        _, mask = cv2.findFundamentalMat(q["keys"][pairs[:, 0], :2], ref["keys"][pairs[:, 1], :2],
                                        cv2.USAC_MAGSAC, 2.0, .999, 10000)
        if mask is not None:
            inliers = mask.ravel().astype(bool)
    for qi, ri in pairs[inliers]:
        votes[int(qi)][int(ref["point_ids"][ri])] += 1
    result = {"image": record["name"], "matches": len(pairs), "geometric_inliers": int(inliers.sum())}
    results.append(result)
    print(json.dumps(result), flush=True)
landmarks = np.load(a.features / "landmarks.npz")
xyz = dict(zip(map(int, landmarks["ids"]), landmarks["xyz"]))
correspondences = []
for qi, counts in votes.items():
    best = counts.most_common()
    if len(best) > 1 and best[0][1] == best[1][1]:
        continue
    point_id, count = best[0]
    if point_id < 0:
        continue
    correspondences.append({"pixel": q["keys"][qi, :2].tolist(), "xyz_unscaled": xyz[point_id].tolist(),
                            "point3D_id": point_id, "reference_views": count})
a.output.write_text(json.dumps({"method": "LightGlue SIFT / exact COLMAP tracks / MAGSAC 2px",
                               "pairs": results, "correspondences": correspondences,
                               "metric_scale_known": False, "calibration_activated": False}, indent=2))
print(json.dumps({"correspondences": len(correspondences)}))
