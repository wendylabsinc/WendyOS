#!/usr/bin/env python3
"""Independent feature probe; only attaches points within 2px of a saved track."""
import argparse
from collections import Counter, defaultdict
import json
from pathlib import Path

import cv2
import numpy as np
import torch
from lightglue import LightGlue, SuperPoint
from lightglue.utils import load_image

p = argparse.ArgumentParser(description=__doc__)
p.add_argument("features", type=Path)
p.add_argument("images", type=Path)
p.add_argument("query", type=Path)
p.add_argument("ranking", type=Path)
p.add_argument("output", type=Path)
a = p.parse_args()
torch.set_num_threads(6)
extractor = SuperPoint(max_num_keypoints=2048).eval()
matcher = LightGlue(features="superpoint").eval()
records = {r["name"]: r for r in json.loads((a.features / "index.json").read_text())}
ranking = sorted(json.loads(a.ranking.read_text())["pairs"], key=lambda r: -r["geometric_inliers"])[:24]
with torch.inference_mode():
    query = extractor.extract(load_image(a.query))
qxy = query["keypoints"][0].numpy()
votes = defaultdict(Counter)
results = []
for row in ranking:
    name = row["image"]
    saved = np.load(a.features / records[name]["file"])
    with torch.inference_mode():
        reference = extractor.extract(load_image(a.images / name))
        pairs = matcher({"image0": query, "image1": reference})["matches"][0].numpy()
    rxy = reference["keypoints"][0].numpy()
    if len(pairs) < 8:
        continue
    _, mask = cv2.findFundamentalMat(qxy[pairs[:, 0]], rxy[pairs[:, 1]], cv2.USAC_MAGSAC, 2., .999, 10000)
    if mask is None:
        continue
    accepted = pairs[mask.ravel().astype(bool)]
    attached = 0
    for qi, ri in accepted:
        distance = np.linalg.norm(saved["keys"][:, :2] - .5 - rxy[ri], axis=1)
        nearest = int(distance.argmin())
        if distance[nearest] <= 2.:
            votes[int(qi)][int(saved["point_ids"][nearest])] += 1
            attached += 1
    result = {"image": name, "matches": len(pairs), "geometric_inliers": len(accepted), "attached_tracks": attached}
    results.append(result)
    print(json.dumps(result), flush=True)
landmarks = np.load(a.features / "landmarks.npz")
xyz = dict(zip(map(int, landmarks["ids"]), landmarks["xyz"]))
points = []
for qi, counts in votes.items():
    best = counts.most_common()
    if len(best) > 1 and best[0][1] == best[1][1]:
        continue
    pid, count = best[0]
    points.append({"pixel": (qxy[qi] + .5).tolist(), "xyz_unscaled": xyz[pid].tolist(),
                   "point3D_id": pid, "reference_views": count})
a.output.write_text(json.dumps({"method": "SuperPoint/LightGlue; nearest COLMAP track within 2px",
                               "pairs": results, "correspondences": points,
                               "association_uncertainty_px": 2., "calibration_activated": False}, indent=2))
print(json.dumps({"correspondences": len(points)}))
