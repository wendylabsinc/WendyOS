#!/usr/bin/env python3
"""Check a frozen camera candidate against new dense MVS points; no fitting."""
import argparse
import json
from pathlib import Path
import sys

import cv2
import numpy as np
import torch
import torch.nn.functional as functional


def depth_file(path):
    with path.open("rb") as stream:
        shape = []
        for _ in range(3):
            chars = bytearray()
            while True:
                ch = stream.read(1)
                if not ch:
                    raise ValueError("truncated depth header")
                if ch == b"&":
                    break
                chars.extend(ch)
            shape.append(int(chars))
        values = np.frombuffer(stream.read(), np.float32)
    return values.reshape(shape, order="F").transpose(1, 0, 2).squeeze()


def sample(field, xy):
    return functional.grid_sample(field.permute(2, 0, 1)[None], xy[None, None], align_corners=False)[0, :, 0].T


def stats(errors, xy):
    return {"points": len(errors), "median_px": float(np.median(errors)) if len(errors) else None,
            "p90_px": float(np.quantile(errors, .9)) if len(errors) else None,
            "within_6px_fraction": float(np.mean(errors <= 6)) if len(errors) else None,
            "coverage_xy_fraction": (np.ptp(xy, axis=0) / [640, 480]).tolist() if len(errors) else None}


p = argparse.ArgumentParser(description=__doc__)
p.add_argument("--source", type=Path, required=True)
p.add_argument("--dense", type=Path, required=True)
p.add_argument("--metadata", type=Path, required=True)
p.add_argument("--query", type=Path, required=True)
p.add_argument("--pose", type=Path, required=True)
p.add_argument("--out", type=Path, required=True)
p.add_argument("--frames", nargs="+", default=["000017.jpg", "000025.jpg", "000033.jpg", "000073.jpg"])
a = p.parse_args()
sys.path.insert(0, str(a.source.resolve()))
from romatch import roma_outdoor

torch.set_num_threads(8)
model = roma_outdoor(device="mps", use_custom_corr=False)
metadata = json.loads(a.metadata.read_text())["images"]
pose = json.loads(a.pose.read_text())
all_errors = {"strict": [], "proposal": []}
all_xy = {"strict": [], "proposal": []}
reports = []
for name in a.frames:
    entry = metadata[name]
    if entry["camera_model"] != "PINHOLE":
        raise ValueError("expected undistorted PINHOLE camera")
    depth = depth_file(a.dense / "stereo/depth_maps" / f"{name}.photometric.bin")
    yy, xx = np.mgrid[0:depth.shape[0]:4, 0:depth.shape[1]:4]
    good = np.isfinite(depth[yy, xx]) & (depth[yy, xx] > 0)
    yy, xx = yy[good], xx[good]
    source_xy = np.c_[xx + .5, yy + .5].astype(np.float32)
    source_size = np.array([entry["width"], entry["height"]])
    normalized = torch.tensor(source_xy / source_size * 2 - 1, dtype=torch.float32, device="mps")
    with torch.inference_mode():
        warp, certainty = model.match(a.dense / "images" / name, a.query, device="mps")
        warp, certainty = warp[0], certainty[0]
        width = warp.shape[1] // 2
        query_xy = sample(warp[:, :width, 2:], normalized)
        returned = sample(warp[:, width:, :2], query_xy)
        c0 = sample(certainty[:, :width, None], normalized)[:, 0]
        c1 = sample(certainty[:, width:, None], query_xy)[:, 0]
        cycle = torch.linalg.vector_norm((returned - normalized) * torch.tensor(source_size / 2, dtype=torch.float32, device="mps"), dim=1)
        query_pixels = ((query_xy + 1) * torch.tensor([320, 240], device="mps")).cpu().numpy()
        c0, c1, cycle = c0.cpu().numpy(), c1.cpu().numpy(), cycle.cpu().numpy()
    fx, fy, cx, cy = entry["params"]
    z = depth[yy, xx]
    optical = np.c_[(source_xy[:, 0] - cx) / fx * z, (source_xy[:, 1] - cy) / fy * z, z]
    transform = np.array(entry["cam_from_world"])
    world = (optical - transform[:, 3]) @ transform[:, :3]
    projected = cv2.projectPoints(world, np.array(pose["rotation_vector"]), np.array(pose["translation_unscaled"]),
                                  np.array(pose["camera_matrix"]), np.array(pose["distortion"]))[0].reshape(-1, 2)
    errors = np.linalg.norm(projected - query_pixels, axis=1)
    report = {"frame": name, "dense_samples": len(z)}
    for label, threshold in [("strict", .5), ("proposal", .1)]:
        keep = (c0 >= threshold) & (c1 >= threshold) & (cycle <= 1.5)
        report[label] = stats(errors[keep], query_pixels[keep])
        all_errors[label].extend(errors[keep].tolist())
        all_xy[label].extend(query_pixels[keep].tolist())
    reports.append(report)
    print(json.dumps(report), flush=True)
    a.out.with_suffix('.progress.json').write_text(json.dumps(reports))
result = {"frames": reports, "aggregate": {label: stats(np.array(all_errors[label]), np.array(all_xy[label]))
                                            for label in all_errors}, "candidate_refitted": False,
          "calibration_activated": False, "metric_scale_known": False}
a.out.write_text(json.dumps(result, indent=2))
