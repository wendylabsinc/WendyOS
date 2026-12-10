"""Immutable SimLab frame evidence retained for retries and pose corrections."""

import hashlib
import io
import json
import math
import zipfile
from pathlib import Path

import numpy as np
from PIL import Image


def canonical(value):
    return json.dumps(value, sort_keys=True, separators=(",", ":"), allow_nan=False).encode()


def media(root, name, expected=None):
    root = Path(root).resolve()
    path = (root / name).resolve()
    if not path.is_relative_to(root):
        raise ValueError("frame evidence must be inside its recording directory")
    data = path.read_bytes()
    if expected is not None and hashlib.sha256(data).hexdigest() != expected:
        raise ValueError(f"capture content differs for {name}")
    return data


def pack_frame(capture, trial, source, observations):
    """Normalize detector-local IDs and enumeration before hashing a delivery."""
    if (
        not all(isinstance(source[key], str) and source[key] for key in ("id", "camera", "rgb"))
        or not math.isfinite(source["time_s"])
        or source["time_s"] < 0
    ):
        raise ValueError("invalid frame identity or time")
    entries = {}
    entries["rgb"] = media(capture, source["rgb"], source.get("rgb_sha256"))
    if source.get("range_source") == "projected_robot_lidar":
        if source.get("depth") or source.get("depth_sha256"):
            raise ValueError("sparse LiDAR frames cannot include capture depth")
        if source.get("registered_depth"):
            if not source.get("registered_depth_sha256"):
                raise ValueError("registered LiDAR depth requires a content digest")
            entries["depth"] = media(trial, source["registered_depth"], source["registered_depth_sha256"])
    elif source.get("depth"):
        entries["depth"] = media(capture, source["depth"], source.get("depth_sha256"))
    rows = []
    for original in observations:
        obs = dict(original)
        obs.pop("object_id", None)
        obs.pop("candidate_ids", None)
        mask = obs.pop("mask", None)
        pixels = media(trial, mask, obs.get("mask_sha256")) if mask else b""
        rows.append((canonical(obs), pixels))
    normalized = []
    for i, (record, pixels) in enumerate(sorted(rows)):
        obs = json.loads(record)
        if pixels:
            # The reference resolves within this frame's journal packet.
            obs["mask"] = f"mask-{i}"
            entries[obs["mask"]] = pixels
        normalized.append(obs)
    entries["metadata"] = canonical([source, normalized])
    output = io.BytesIO()
    with zipfile.ZipFile(output, "w") as archive:
        for key, value in entries.items():
            # A fixed ZIP timestamp keeps a later retry byte-identical.
            archive.writestr(zipfile.ZipInfo(key), value, compress_type=zipfile.ZIP_DEFLATED)
    return output.getvalue()


def load_packet(blob):
    with zipfile.ZipFile(io.BytesIO(blob)) as archive:
        source, observations = json.loads(archive.read("metadata"))
        with Image.open(io.BytesIO(archive.read("rgb"))) as image:
            rgb = np.asarray(image.convert("RGB"))
        depth = None
        if source.get("depth") or source.get("registered_depth"):
            depth = np.load(io.BytesIO(archive.read("depth")), allow_pickle=False)
        masks = []
        for obs in observations:
            mask = None
            if "mask" in obs:
                with Image.open(io.BytesIO(archive.read(obs["mask"]))) as image:
                    mask = np.asarray(image.convert("1"))
            masks.append(mask)
    return source, observations, rgb, depth, masks
