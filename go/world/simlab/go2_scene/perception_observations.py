"""Place mask detections in the capture's world frame and associate static objects."""

from dataclasses import dataclass
import math

import numpy as np


@dataclass
class Frame:
    camera: str
    captured_at_s: float
    evidence: str
    intrinsics: dict
    world_from_camera: object = None
    depth_m: object = None


def depth_layers(z):
    """Depth-contiguous layers, nearest first, and the index of the largest layer."""
    order = np.argsort(z)
    sorted_z = z[order]
    gaps = np.flatnonzero(np.diff(sorted_z) > np.maximum(0.04, 0.02 * sorted_z[:-1])) + 1
    layers = np.split(order, gaps)
    main = max(range(len(layers)), key=lambda i: len(layers[i]))
    return layers, main


def observe(frame, label, score, bbox_xyxy, mask=None, *, sparse=False, min_lidar_points=5):
    """Return a JSON-safe observation. Bounds use original pixels and exclusive maxima."""
    if not frame.camera or not frame.evidence or not label:
        raise ValueError("camera, evidence and label must be nonempty")
    if not math.isfinite(frame.captured_at_s) or not 0 <= score <= 1:
        raise ValueError("invalid capture time or detector score")
    k = frame.intrinsics
    h, w = int(k["height"]), int(k["width"])
    box = np.asarray(bbox_xyxy, dtype=float)
    if box.shape != (4,) or not np.isfinite(box).all():
        raise ValueError("bbox_xyxy must contain four finite pixel coordinates")
    box = np.clip(box, [0, 0, 0, 0], [w, h, w, h])
    if box[2] <= box[0] or box[3] <= box[1]:
        raise ValueError("empty detection box")
    obs = {
        "camera": frame.camera, "captured_at_s": float(frame.captured_at_s),
        "evidence": frame.evidence, "label": label, "score": float(score),
        "bbox_xyxy": box.tolist(), "position_m": None, "uncertainty_m": None,
        "support_pixels": 0,
    }
    if frame.depth_m is None or frame.world_from_camera is None or mask is None:
        obs["geometry"] = "image_only"
        return obs
    depth = np.asarray(frame.depth_m)
    support = np.asarray(mask)
    if depth.shape != (h, w) or support.shape != (h, w):
        raise ValueError("depth and instance mask must align with the original RGB pixels")
    if support.dtype != np.bool_:
        raise ValueError("instance mask must be boolean")
    pose = np.asarray(frame.world_from_camera, dtype=float)
    if pose.shape != (4, 4) or not np.isfinite(pose).all():
        raise ValueError("world_from_camera must be a finite 4x4 optical-to-world pose")
    rotation = pose[:3, :3]
    if (not np.allclose(pose[3], [0, 0, 0, 1])
            or not np.allclose(rotation.T @ rotation, np.eye(3), atol=1e-5)
            or not math.isclose(np.linalg.det(rotation), 1, abs_tol=1e-5)):
        raise ValueError("world_from_camera must be a rigid transform")
    fx, fy, cx, cy = (float(k[key]) for key in ("fx", "fy", "cx", "cy"))
    if not np.isfinite([fx, fy, cx, cy]).all() or min(fx, fy) <= 0:
        raise ValueError("invalid pinhole intrinsics")

    x0, y0 = np.floor(box[:2]).astype(int)
    x1, y1 = np.ceil(box[2:]).astype(int)
    v, u = np.nonzero(support[y0:y1, x0:x1])
    u, v = u + x0, v + y0
    z = depth[v, u]
    valid = np.isfinite(z) & (z > 0)
    n_mask = len(z)
    required = min_lidar_points if sparse else max(5, 0.5 * n_mask)
    if n_mask == 0 or np.count_nonzero(valid) < required:
        obs["geometry"] = "insufficient_lidar" if sparse else "insufficient_depth"
        return obs
    z, u, v = z[valid], u[valid], v[valid]
    # A close oblique surface can span many depths. Split at range discontinuities,
    # allowing smooth variation across an instance. Reject two comparable layers.
    layers, main = depth_layers(z)
    inlier = layers[main]
    if len(inlier) < max(min_lidar_points if sparse else 5, 0.65 * len(z)):
        obs["geometry"] = "inconsistent_depth"
        return obs
    # In a projected scan the two sensors have different lines of sight. A
    # smaller coherent layer in front can be the object while the dominant
    # background was visible from the LiDAR. Abstain on this association.
    if sparse and any(len(nearer) >= max(3, 0.15 * len(z)) for nearer in layers[:main]):
        obs["geometry"] = "ambiguous_lidar_foreground"
        return obs
    z, u, v = z[inlier], u[inlier], v[inlier]
    xyz = np.column_stack(((u - cx) * z / fx, (v - cy) * z / fy, z))
    surface = np.median(xyz, axis=0)
    # A descriptive support radius, not a probabilistic error bound on the object centre.
    spread = np.quantile(np.linalg.norm(xyz - surface, axis=1), 0.75)
    obs.update(
        geometry="masked_lidar" if sparse else "masked_depth",
        position_m=(rotation @ surface + pose[:3, 3]).tolist(),
        uncertainty_m=float(max(spread, surface[2] / min(fx, fy))), support_pixels=len(z),
    )
    return obs


class ObjectMap:
    """Associate static scene instances in 3D. Leave competing associations unresolved."""

    def __init__(self, gate_m=0.75, fresh_for_s=2.0):
        if not math.isfinite(gate_m) or gate_m <= 0:
            raise ValueError("gate_m must be positive and finite")
        if not math.isfinite(fresh_for_s) or fresh_for_s < 0:
            raise ValueError("fresh_for_s must be nonnegative and finite")
        self.gate_m = gate_m
        self.fresh_for_s = fresh_for_s
        self._objects = {}
        self._last_capture = {}
        self._view_support = {}

    @staticmethod
    def _distinct_best(distances):
        """Resolve a nearest neighbour when the second choice is distinctly farther away."""
        best = sorted(distances)
        if len(best) == 1 or (best and best[1][0] - best[0][0] > max(0.08, 0.25 * best[1][0])):
            return best[0][1]
        return None

    @staticmethod
    def _separate_boxes(first, second):
        # Compare the intersection to the smaller detection so a nested or duplicate
        # box cannot create a new ID alongside an instance claimed in the same image.
        a, b = first["bbox_xyxy"], second["bbox_xyxy"]
        width = max(0.0, min(a[2], b[2]) - max(a[0], b[0]))
        height = max(0.0, min(a[3], b[3]) - max(a[1], b[1]))
        smaller = min((r[2]-r[0]) * (r[3]-r[1]) for r in (a, b))
        return width * height <= 0.1 * smaller

    def update(self, observations):
        """Associate one camera's simultaneous observations before updating any objects."""
        result = [dict(obs, object_id=None, candidate_ids=[]) for obs in observations]
        if not result:
            return result
        camera, at = result[0]["camera"], result[0]["captured_at_s"]
        if any((obs["camera"], obs["captured_at_s"]) != (camera, at) for obs in result):
            raise ValueError("update takes one camera frame at a time")
        if at < self._last_capture.get(camera, -math.inf):
            raise ValueError("observations must arrive in capture order for each camera")
        self._last_capture[camera] = at
        claims = {}
        neighbours = []
        for j, obs in enumerate(result):
            distances = []
            neighbours.append(distances)
            if obs["position_m"] is None:
                continue
            for oid, obj in self._objects.items():
                if obs["label"] != obj["label"]:
                    continue
                # A fixed and a mobile camera often see different faces of the same box.
                views = [(math.dist(obs["position_m"], point), radius)
                         for point, radius in self._view_support[oid].values()]
                if min(dist for dist, _ in views) <= self.gate_m:
                    obs["candidate_ids"].append(oid)
                # A lone nearby candidate still needs geometric support. Require at
                # least one pair of measured surface patches to overlap in range.
                compatible = [dist for dist, radius in views
                              if dist <= min(self.gate_m, radius + obs["uncertainty_m"])]
                if compatible:
                    dist = min(compatible)
                    distances.append((dist, oid))
                    claims.setdefault(oid, []).append((dist, j))
        owners = {}
        for j, distances in enumerate(neighbours):
            oid = self._distinct_best(distances)
            if oid is not None and self._distinct_best(claims[oid]) == j:
                owners[oid] = j
        for j, obs in enumerate(result):
            if obs["position_m"] is None:
                continue
            oid = next((oid for oid in obs["candidate_ids"] if owners.get(oid) == j), None)
            if oid is not None:
                obj = self._objects[oid]
            else:
                if any(oid not in owners or not self._separate_boxes(obs, result[owners[oid]])
                       for oid in obs["candidate_ids"]):
                    continue
                # Every nearby known object is visible elsewhere in this same frame.
                oid = f"object-{len(self._objects) + 1}"
                obj = {"object_id": oid, "label": obs["label"], "first_seen_s": at,
                       "last_seen_s": at, "views": {}}
                self._objects[oid] = obj
                self._view_support[oid] = {}
            obs["object_id"] = oid
            obs["candidate_ids"] = []
            obj["first_seen_s"] = min(at, obj["first_seen_s"])
            obj["views"][camera] = obs["evidence"]
            self._view_support[oid][camera] = (list(obs["position_m"]), obs["uncertainty_m"])
            if at >= obj["last_seen_s"]:
                obj.update(position_m=list(obs["position_m"]), uncertainty_m=obs["uncertainty_m"],
                           last_seen_s=at, evidence=obs["evidence"])
        return result

    def snapshot(self, now_s):
        """Report the last measurement; freshness is relative to the caller's capture clock."""
        if not math.isfinite(now_s) or any(obj["last_seen_s"] > now_s for obj in self._objects.values()):
            raise ValueError("snapshot time must be finite and at or after the last sighting")
        result = []
        for obj in self._objects.values():
            age = float(now_s - obj["last_seen_s"])
            result.append(dict(obj, views=dict(obj["views"]), position_m=list(obj["position_m"]),
                               age_s=age, freshness="recent" if age <= self.fresh_for_s else "last_seen",
                               cameras=sorted(obj["views"])))
        return result
