#!/usr/bin/env python3
"""Export existing COLMAP descriptors and exact track identities for matching."""
import argparse
import json
from pathlib import Path
import sqlite3

import numpy as np
import pycolmap

p = argparse.ArgumentParser(description=__doc__)
p.add_argument("reference", type=Path)
p.add_argument("query_database", type=Path)
p.add_argument("output", type=Path)
a = p.parse_args()
a.output.mkdir(parents=True, exist_ok=True)
r = json.loads((a.reference / "reconstruction.json").read_text())
model = pycolmap.Reconstruction(a.reference / "sparse" / str(r["best_model"]))
db = sqlite3.connect(a.query_database)
records = []
for image_id, name, camera_id in db.execute("select image_id,name,camera_id from images"):
    if image_id not in model.images and name != "fixed-camera.jpg":
        continue
    rows, cols, data = db.execute("select rows,cols,data from keypoints where image_id=?", (image_id,)).fetchone()
    keys = np.frombuffer(data, np.float32).reshape(rows, cols)
    rows, cols, data = db.execute("select rows,cols,data from descriptors where image_id=?", (image_id,)).fetchone()
    desc = np.frombuffer(data, np.uint8).reshape(rows, cols)
    ids = np.full(rows, -1, dtype=np.int64)
    if image_id in model.images:
        for i, pt in enumerate(model.images[image_id].points2D):
            if pt.has_point3D():
                ids[i] = pt.point3D_id
        keep = ids >= 0
    else:
        keep = np.ones(rows, dtype=bool)
    width, height = db.execute("select width,height from cameras where camera_id=?", (camera_id,)).fetchone()
    file = f"{image_id}.npz"
    np.savez_compressed(a.output / file, keys=keys[keep], descriptors=desc[keep], point_ids=ids[keep], size=[width, height])
    records.append({"image_id": image_id, "name": name, "file": file, "count": int(keep.sum())})
np.savez_compressed(a.output / "landmarks.npz", ids=np.array(list(model.points3D), dtype=np.int64),
                    xyz=np.array([pt.xyz for pt in model.points3D.values()]))
(a.output / "index.json").write_text(json.dumps(records))
