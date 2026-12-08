#!/usr/bin/env python3
"""Measure fixed-camera visual correspondences to an unscaled SfM reference.

This is a correspondence probe, not a camera calibration or permission to move.
The reference/database are copied so the completed reconstruction stays intact.
"""
import argparse
from collections import Counter, defaultdict
import json
import pathlib
import shutil
import sqlite3

import numpy as np
import pycolmap as colmap


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("reference", type=pathlib.Path)
    parser.add_argument("camera_image", type=pathlib.Path)
    parser.add_argument("output", type=pathlib.Path)
    args = parser.parse_args()
    args.output.mkdir(parents=True, exist_ok=True)
    summary = json.loads((args.reference / "reconstruction.json").read_text())
    model = colmap.Reconstruction(args.reference / "sparse" / str(summary["best_model"]))
    database = args.output / "database.db"
    shutil.copy2(args.reference / "database.db", database)
    images = args.output / "images"
    images.mkdir()
    name = "fixed-camera.jpg"
    shutil.copy2(args.camera_image, images / name)
    extraction = colmap.FeatureExtractionOptions()
    extraction.num_threads = 4
    reader = colmap.ImageReaderOptions()
    reader.camera_model = "SIMPLE_RADIAL"
    colmap.extract_features(database, images, image_names=[name], camera_mode=colmap.CameraMode.SINGLE,
                            reader_options=reader, extraction_options=extraction, device=colmap.Device.cpu)
    pairs = args.output / "pairs.txt"
    pairs.write_text("".join(f"{name} {image.name}\n" for image in model.images.values()))
    pairing = colmap.ImportedPairingOptions()
    pairing.match_list_path = str(pairs)
    matching = colmap.FeatureMatchingOptions()
    matching.num_threads = 4
    colmap.match_image_pairs(database, matching_options=matching, pairing_options=pairing, device=colmap.Device.cpu)
    db = sqlite3.connect(database)
    target_id = db.execute("select image_id from images where name=?", (name,)).fetchone()[0]
    rows, cols, data = db.execute("select rows,cols,data from keypoints where image_id=?", (target_id,)).fetchone()
    keypoints = np.frombuffer(data, dtype=np.float32).reshape(rows, cols)[:, :2]
    votes = defaultdict(Counter)
    pair_counts = []
    for pair_id, rows, cols, data in db.execute("select pair_id,rows,cols,data from two_view_geometries where rows>0"):
        left, right = colmap.pair_id_to_image_pair(pair_id)
        if target_id not in (left, right):
            continue
        other = right if left == target_id else left
        if other not in model.images:
            continue
        matches = np.frombuffer(data, dtype=np.uint32).reshape(rows, cols)
        if right == target_id:
            matches = matches[:, ::-1]
        supported = 0
        for query_index, reference_index in matches:
            point = model.images[other].points2D[int(reference_index)]
            if point.has_point3D():
                votes[int(query_index)][int(point.point3D_id)] += 1
                supported += 1
        pair_counts.append({"image": model.images[other].name, "geometric_matches": rows,
                            "matches_with_3d": supported})
    correspondences = []
    for query_index, candidates in votes.items():
        ordered = candidates.most_common()
        if len(ordered) > 1 and ordered[0][1] == ordered[1][1]:
            continue
        point_id, count = ordered[0]
        correspondences.append({"pixel": keypoints[query_index].tolist(),
                                "xyz_unscaled": model.points3D[point_id].xyz.tolist(),
                                "reference_views": count, "point3D_id": point_id})
    result = {"schema": 1, "correspondences": correspondences, "pairs": pair_counts,
              "metric_scale_known": False, "pose_solved": False, "calibration_activated": False}
    (args.output / "correspondences.json").write_text(json.dumps(result, indent=2) + "\n")
    print(json.dumps({"correspondences": len(correspondences), "matched_reference_views": len(pair_counts),
                      "calibration_activated": False}))


if __name__ == "__main__":
    main()
