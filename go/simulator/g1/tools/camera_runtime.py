"""Small NumPy inference bundle for the trained RGB candidate scorer."""
import hashlib
import json
from pathlib import Path
import time

import numpy as np

from camera_scorer import CAMERA_FEATURE_NAMES, camera_descriptor, camera_features


def sha(path):
    return hashlib.sha256(Path(path).read_bytes()).hexdigest()


def ambiguity_margin(scores, poses):
    best = int(np.argmax(scores))
    delta = poses - poses[best]
    different = (np.linalg.norm(delta[:, :2], axis=1) > .45) | (np.abs((delta[:, 2] + np.pi) % (2 * np.pi) - np.pi) > np.deg2rad(15))
    return float(scores[best] - np.max(scores[different])) if different.any() else 100.


class Localizer:
    """Only RGB enters inference. Reference poses describe the surveyed map."""
    def __init__(self, directory, scene_hash):
        root = Path(directory)
        self.info = json.loads((root / "runtime.json").read_text())
        if self.info.get("schema") != "wendy.camera-runtime.v1" or self.info.get("scene_sha256") != scene_hash:
            raise ValueError("camera model does not match this reference scene")
        for name in ("runtime.npz", "bank.npz"):
            if sha(root / name) != self.info["files"][name]:
                raise ValueError("camera artifact checksum mismatch")
        for name in ("site-scene.json", "source.wendysite"):
            if name in self.info["files"] and sha(root / name) != self.info["files"][name]:
                raise ValueError("site artifact checksum mismatch")
        with np.load(root / "runtime.npz", allow_pickle=False) as data:
            self.mean, self.std = data["mean"], data["std"]
            self.layers = [(data[f"w{i}"], data[f"b{i}"]) for i in range(len(self.info["hidden"]) + 1)]
        with np.load(root / "bank.npz", allow_pickle=False) as data:
            self.descriptors, self.poses = data["descriptors"], data["poses"]
        if self.descriptors.shape != (len(self.poses), 320) or self.poses.shape[1:] != (3,) or not 32 <= len(self.poses) <= 100000:
            raise ValueError("invalid camera reference bank")
        dimension = len(CAMERA_FEATURE_NAMES)
        if self.mean.shape != (dimension,) or self.std.shape != (dimension,) or np.any(self.std <= 0):
            raise ValueError("invalid camera normalization")
        for weight, bias in self.layers:
            if weight.ndim != 2 or weight.shape[1] != dimension or bias.shape != (len(weight),):
                raise ValueError("invalid camera network")
            dimension = len(weight)
        arrays = [self.mean, self.std, self.descriptors, self.poses, *[x for pair in self.layers for x in pair]]
        if dimension != 1 or not all(np.isfinite(x).all() for x in arrays):
            raise ValueError("non-finite camera model")

    def infer(self, rgb):
        started = time.perf_counter()
        descriptor = camera_descriptor(rgb)
        distances = np.mean((self.descriptors - descriptor) ** 2, axis=1)
        selected = np.argsort(distances, kind="stable")[:32]
        values = (camera_features(descriptor, self.descriptors[selected]) - self.mean) / self.std
        for i, (weight, bias) in enumerate(self.layers):
            values = values @ weight.T + bias
            if i + 1 < len(self.layers):
                values = np.maximum(values, 0)
        raw = values[:, 0]
        index = int(np.argmax(raw))
        cal = self.info["calibration"]
        confidence = float(1 / (1 + np.exp(-np.clip(raw[index] * cal["scale"] + cal["bias"], -50, 50))))
        distance = float(distances[selected[index]])
        margin = ambiguity_margin(raw, self.poses[selected])
        accepted = (confidence >= self.info["threshold"] and distance <= self.info["max_distance"]
                    and margin >= self.info.get("min_margin", 0.)
                    and float(np.std(rgb)) >= 8)
        return {"status": "estimated" if accepted else "uncertain", "pose": self.poses[selected[index]].tolist() if accepted else None,
                "candidate_pose": self.poses[selected[index]].tolist(),
                "confidence": confidence, "appearance_distance": distance,
                "ambiguity_margin": margin,
                "latency_ms": (time.perf_counter() - started) * 1000,
                "model_sha256": self.info["source_weights_sha256"], "frame": self.info.get("frame", "house-map"), "origin": "simulated",
                "height_m": self.info["camera"]["height_m"], "pose_kind": "x_y_yaw_at_calibrated_height"}
