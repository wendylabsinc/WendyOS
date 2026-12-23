#!/usr/bin/env python3
"""Directly match saved 3D-track pixels to the fixed view; require round trips."""
import argparse
from collections import defaultdict
import hashlib
import json
from pathlib import Path
import sys
import time

import numpy as np
import torch
import torch.nn.functional as F

p = argparse.ArgumentParser(description=__doc__)
p.add_argument("--source", type=Path, required=True)
p.add_argument("--features", type=Path, required=True)
p.add_argument("--images", type=Path, required=True)
p.add_argument("--query", type=Path, required=True)
p.add_argument("--out", type=Path, required=True)
p.add_argument("--frames", nargs="+", default=["000009.jpg", "000017.jpg", "000025.jpg", "000041.jpg", "000049.jpg", "000057.jpg"])
p.add_argument("--device", choices=["cpu", "mps"], default="mps")
p.add_argument("--min-certainty", type=float, default=.5, help="Visual proposal filter only; geometric validation remains separate")
p.add_argument("--resume", action="store_true", help="Reuse matching completed under exactly the same input hash and settings")
a = p.parse_args()
if not 0 <= a.min_certainty <= 1:
    p.error("min-certainty must be in [0,1]")
sys.path.insert(0, str(a.source.resolve()))
from romatch import roma_outdoor
from PIL import Image

index = {r["name"]: r for r in json.loads((a.features / "index.json").read_text())}
skipped = [name for name in a.frames if name not in index]
frames = [name for name in a.frames if name in index]
if not frames:
    raise ValueError("no requested frame has a reconstructed feature track")
torch.set_num_threads(8)
torch.manual_seed(73)
print(json.dumps({"stage": "loading_model", "device": a.device, "skipped_unregistered": skipped}), flush=True)
model = roma_outdoor(device=a.device, coarse_res=560, upsample_res=864, use_custom_corr=False)
qw, qh = Image.open(a.query).size
votes = defaultdict(list)
reports = []
identity = {"query_sha256": hashlib.sha256(a.query.read_bytes()).hexdigest(),
            "feature_index_sha256": hashlib.sha256((a.features / "index.json").read_bytes()).hexdigest(),
            "min_certainty": a.min_certainty, "max_cycle_px": 3}
checkpoint = a.out.with_suffix('.partial.json')
if a.resume and checkpoint.exists():
    saved = json.loads(checkpoint.read_text())
    if saved["identity"] != identity:
        raise ValueError("matching checkpoint input/settings mismatch")
    votes.update({int(k): value for k, value in saved["votes"].items()})
    reports = saved["reports"]
completed = {report["frame"] for report in reports}


def sample(field, xy):
    return F.grid_sample(field.permute(2, 0, 1)[None], xy[None, None],
                         align_corners=False, mode="bilinear")[0, :, 0].T


for name in frames:
    if name in completed:
        continue
    started = time.monotonic()
    print(json.dumps({"stage": "matching", "frame": name}), flush=True)
    data = np.load(a.features / index[name]["file"])
    xy = torch.from_numpy(data["keys"][:, :2].copy()).to(a.device)
    size = torch.from_numpy(data["size"].astype(np.float32)).to(a.device)
    xy = xy / size * 2 - 1
    with torch.inference_mode():
        warp, certainty = model.match(a.images / name, a.query, device=a.device)
        warp, certainty = warp[0], certainty[0]
        width = warp.shape[1] // 2
        forward, backward = warp[:, :width], warp[:, width:]
        target = sample(forward[:, :, 2:], xy)
        returned = sample(backward[:, :, :2], target)
        confidence = sample(certainty[:, :width, None], xy)[:, 0]
        reverse_confidence = sample(certainty[:, width:, None], target)[:, 0]
        round_trip = torch.linalg.vector_norm((returned - xy) * size / 2, dim=1)
        keep = (confidence >= a.min_certainty) & (reverse_confidence >= a.min_certainty) & (round_trip <= 3)
        uv = ((target + 1) * torch.tensor([qw, qh], device=a.device) / 2).cpu().numpy()
        mask = keep.cpu().numpy()
    for pid, point in zip(data["point_ids"][mask], uv[mask]):
        votes[int(pid)].append(point.tolist())
    result = {"frame": name, "accepted_round_trip_tracks": int(mask.sum()), "total_tracks": len(mask),
              "elapsed_s": time.monotonic() - started}
    reports.append(result)
    print(json.dumps(result), flush=True)
    a.out.parent.mkdir(parents=True, exist_ok=True)
    a.out.with_suffix('.progress.json').write_text(json.dumps(reports))
    checkpoint.write_text(json.dumps({"identity": identity, "reports": reports, "votes": votes}))
landmarks = np.load(a.features / "landmarks.npz")
xyz = dict(zip(map(int, landmarks["ids"]), landmarks["xyz"]))
rows = []
for pid, observations in votes.items():
    points = np.array(observations)
    median = np.median(points, axis=0)
    if np.max(np.linalg.norm(points - median, axis=1)) > 4:
        continue
    rows.append({"point3D_id": pid, "pixel": median.tolist(), "xyz_unscaled": xyz[pid].tolist(),
                 "reference_views": len(points)})
a.out.write_text(json.dumps({"method": f"RoMa outdoor; confidence >={a.min_certainty} both ways; round trip <=3px; inter-view agreement <=4px",
                             "identity": identity, "reports": reports, "skipped_unregistered": skipped,
                             "correspondences": rows, "calibration_activated": False}, indent=2))
print(json.dumps({"correspondences": len(rows)}), flush=True)
