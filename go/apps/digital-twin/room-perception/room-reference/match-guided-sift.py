#!/usr/bin/env python3
"""Pose-guided descriptor proposals; these are not independent pose validation."""
import argparse
from collections import Counter, defaultdict
import json
from pathlib import Path

import cv2
import numpy as np

p = argparse.ArgumentParser(description=__doc__)
p.add_argument("--features", type=Path, required=True)
p.add_argument("--pose", type=Path, required=True)
p.add_argument("--out", type=Path, required=True)
a = p.parse_args()
pose = json.loads(a.pose.read_text())
index = json.loads((a.features / "index.json").read_text())
query = np.load(a.features / next(r["file"] for r in index if r["name"] == "fixed-camera.jpg"))
landmarks = np.load(a.features / "landmarks.npz")
xyz = dict(zip(map(int, landmarks["ids"]), landmarks["xyz"]))
k = np.array(pose["camera_matrix"])
dist = np.array(pose["distortion"])
rvec = np.array(pose["rotation_vector"])
tvec = np.array(pose["translation_unscaled"])
rotation = cv2.Rodrigues(rvec)[0]
qdesc = query["descriptors"].astype(float)
qdesc /= np.maximum(np.linalg.norm(qdesc, axis=1, keepdims=True), 1e-10)
qxy = query["keys"][:, :2]
votes = defaultdict(Counter)
for record in index:
    if record["name"] == "fixed-camera.jpg":
        continue
    ref = np.load(a.features / record["file"])
    points = np.array([xyz[int(i)] for i in ref["point_ids"]])
    projected = cv2.projectPoints(points, rvec, tvec, k, dist)[0].reshape(-1, 2)
    in_front = (points @ rotation.T + tvec)[:, 2] > 0
    desc = ref["descriptors"].astype(float)
    desc /= np.maximum(np.linalg.norm(desc, axis=1, keepdims=True), 1e-10)
    for pid, prediction, feature, visible in zip(ref["point_ids"], projected, desc, in_front):
        if not visible or not (0 <= prediction[0] < 640 and 0 <= prediction[1] < 480):
            continue
        nearby = np.flatnonzero(np.linalg.norm(qxy - prediction, axis=1) <= 32)
        if len(nearby) < 2:
            continue
        distance = np.linalg.norm(qdesc[nearby] - feature, axis=1)
        order = np.argsort(distance)
        if distance[order[0]] < .7 and distance[order[0]] < .8 * distance[order[1]]:
            votes[int(nearby[order[0]])][int(pid)] += 1
rows = []
for query_id, candidates in votes.items():
    best = candidates.most_common()
    pid, count = best[0]
    if count < 2 or (len(best) > 1 and count < 2 * best[1][1]):
        continue
    rows.append({"point3D_id": pid, "pixel": qxy[query_id].tolist(), "xyz_unscaled": xyz[pid].tolist(), "reference_views": count})
a.out.write_text(json.dumps({"method": "guided RootSIFT:32px search,.8 ratio,2-view support; not independent validation",
                             "independent_validation": False, "correspondences": rows, "calibration_activated": False}, indent=2))
print(json.dumps({"correspondences": len(rows)}))
