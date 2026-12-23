"""Bounded, simulator-first passive point-map localization.

Inputs are measured body-frame XYZ and odometry, never scene IDs, simulator
geometry or truth poses. Elevated returns at 1.3--2.8 m above the declared floor
are a structural proxy, not a semantic classifier: tall furniture/ceilings can
still require rejection. This planar prototype assumes a level, fixed floor.
It does not issue commands, establish navigation clearance, or revise a map.

The local frame starts at the first odometry pose of each epoch. Saved maps use
local XY and floor-relative Z. room_from_local applies rotation then translation.
The caller validates acquisition timestamps and excludes its active provisional
map from saved_rooms. Spatial evidence here does not replace freshness checks.
"""

import hashlib
import math

import numpy as np


def _wrap(yaw):
    return (float(yaw)+math.pi) % (2*math.pi)-math.pi


def _rotate(xy, yaw):
    c, s = math.cos(yaw), math.sin(yaw)
    return np.asarray(xy) @ np.array([[c, s], [-s, c]])


def _apply(xy, pose):
    return _rotate(xy, pose[2])+pose[:2]


def _compose(a, b):
    return np.array([*_apply(np.asarray(b[:2]), a), _wrap(a[2]+b[2])])


def _inverse(pose):
    return np.array([*_rotate(-np.asarray(pose[:2]), -pose[2]), _wrap(-pose[2])])


def _sample(points, limit, voxel=.08):
    if not len(points):
        return points.copy()
    keys = np.floor(points/voxel).astype(np.int64)
    _, indices = np.unique(keys, axis=0, return_index=True)
    result = points[indices]
    if len(result) > limit:
        result = result[np.linspace(0, len(result)-1, limit, dtype=int)]
    return result


def _nearest(points, target):
    # Callers bound both dimensions; no unbounded pairwise allocation.
    distance = ((points[:, None, :]-target[None, :, :])**2).sum(axis=2)
    indices = distance.argmin(axis=1)
    return indices, np.sqrt(distance[np.arange(len(points)), indices])


def _shape(points, min_points=24):
    if len(points) < min_points:
        return False
    eigenvalues = np.linalg.eigvalsh(np.cov(points.T))
    return eigenvalues[0] >= .035 and eigenvalues[1] >= .25


def _measure(source, target, pose):
    _, distances = _nearest(_apply(source, pose), target)
    trimmed = np.sort(distances)[:max(1, int(.85*len(distances)))]
    residual = float(np.sqrt(np.mean(trimmed**2)))
    coverage = float(np.mean(distances <= .18))
    return {"pose": np.asarray(pose), "residual": residual, "coverage": coverage,
            "p90": float(np.quantile(distances, .9)), "cost": residual+.25*(1-coverage)}


def _anchor_overlap(source, target, pose):
    """Check a confirmed transform against the visible part of its frozen map.

    Unmapped query returns are neither agreement nor contradictory evidence.
    This does not search for an alignment. At least 24 distinct query samples
    and 16 distinct anchor samples must agree within 18 cm, with <=10 cm RMS.
    Both point sets must retain the existing two-dimensional spread checks:
    covariance eigenvalues >= .035 and .25 square metres. A single observed
    wall cannot retain room trust merely because local odometry still tracks.
    """
    placed = _apply(source, pose)
    indices, distances = _nearest(placed, target)
    inliers = np.flatnonzero(distances <= .18)
    anchor_indices = np.unique(indices[inliers])
    residual = float(np.sqrt(np.mean(distances[inliers]**2))) if len(inliers) else None
    query = placed[inliers]
    anchor = target[anchor_indices]
    spread = np.linalg.eigvalsh(np.cov(query.T)).tolist() if len(query) >= 3 else [0., 0.]
    accepted = (len(inliers) >= 24 and len(anchor_indices) >= 16 and
                residual is not None and residual <= .10 and _shape(query) and _shape(anchor, min_points=16))
    return {"accepted": bool(accepted), "residual_m": residual,
            "query_inliers": int(len(inliers)), "distinct_anchor_points": int(len(anchor_indices)),
            "query_coverage": float(len(inliers)/len(source)), "spread_eigenvalues_m2": spread,
            "kind": "measured overlap at the fixed confirmed room transform; not calibrated confidence"}


def _icp(source, target, initial, *, radius, iterations):
    pose = np.asarray(initial, dtype=float).copy()
    for _ in range(iterations):
        indices, distances = _nearest(_apply(source, pose), target)
        valid = np.flatnonzero(distances < radius)
        if len(valid) < 16:
            return None
        keep = valid[np.argsort(distances[valid])[:max(16, int(.85*len(valid)))]]
        a, b = source[keep], target[indices[keep]]
        ca, cb = a.mean(axis=0), b.mean(axis=0)
        a, b = a-ca, b-cb
        yaw = math.atan2(float(np.sum(a[:, 0]*b[:, 1]-a[:, 1]*b[:, 0])), float(np.sum(a*b)))
        updated = np.array([*(cb-_rotate(ca, yaw)), yaw])
        change = np.linalg.norm(updated[:2]-pose[:2])+abs(_wrap(updated[2]-pose[2]))
        pose = updated
        if change < 1e-5:
            break
    return _measure(source, target, pose)


def _separate(a, b):
    return np.linalg.norm(a[:2]-b[:2]) > .3 or abs(_wrap(a[2]-b[2])) > .20


def _global_fits(source, target):
    small = _sample(source, 64, .12)
    reference = _sample(target, 192, .12)
    center, low, high = reference.mean(axis=0), reference.min(axis=0), reference.max(axis=0)
    proposals = []
    # Fixed work budget: 36 headings, six geometry-derived translation seeds,
    # eight coarse iterations, at most 16 detailed refinements per room.
    for yaw in np.arange(36)*2*math.pi/36-math.pi:
        rotated = _rotate(small, yaw)
        a, b = rotated.min(axis=0), rotated.max(axis=0)
        translations = [center-rotated.mean(axis=0), (low+high-a-b)/2]
        translations.extend(np.array([low[0] if x == 0 else high[0], low[1] if y == 0 else high[1]])-
                            np.array([a[0] if x == 0 else b[0], a[1] if y == 0 else b[1]])
                            for x, y in ((0, 0), (0, 1), (1, 0), (1, 1)))
        for translation in translations:
            fit = _icp(small, reference, [*translation, yaw], radius=1.2, iterations=8)
            if fit is not None and fit["coverage"] >= .55 and fit["residual"] < .25:
                proposals.append(fit)
    seeds = []
    for fit in sorted(proposals, key=lambda x: x["cost"]):
        if all(_separate(fit["pose"], old["pose"]) for old in seeds):
            seeds.append(fit)
        if len(seeds) == 16:
            break
    result = []
    for seed in seeds:
        fit = _icp(source, target, seed["pose"], radius=.35, iterations=14)
        if fit is not None and fit["coverage"] >= .80 and fit["residual"] <= .10 and fit["p90"] <= .25:
            result.append(fit)
    return sorted(result, key=lambda x: x["cost"])


class PoseTracker:
    """Local odometry correction and conservative recognition of saved maps.

    ``trusted`` permits use of the returned local pose. ``room_trusted`` and a
    non-None room_id additionally require an unambiguous saved-map match on two
    independently changed viewpoints. Ambiguous identity never assigns a room.
    Call reset() after sustained local tracking loss before starting a new map.
    """

    def __init__(self, *, floor_z_body=-1.0, max_map_points=2048, recognition_views=2):
        if not math.isfinite(floor_z_body) or abs(floor_z_body) > 10:
            raise ValueError("floor_z_body must be a finite body-frame floor height")
        if not 128 <= max_map_points <= 4096 or not 2 <= recognition_views <= 8:
            raise ValueError("invalid map/evidence budget")
        self.floor_z_body = float(floor_z_body)
        self.max_map_points = int(max_map_points)
        self.recognition_views = int(recognition_views)
        self.reset()

    def reset(self):
        self.epoch = None
        self._odometry = None
        self._pose = np.zeros(3)
        self._structure = np.empty((0, 3))
        self._candidate = None
        self._recognized = None
        self._room_cache = {}

    def export_structure(self):
        """An owned Nx3 array in local XY / floor-relative Z coordinates."""
        return self._structure.copy()

    def _result(self, state, reason, *, local_trusted, residual=None, coverage=None, anchor_support=None):
        recognized = self._recognized if state == "recognized" else None
        return {"local_pose": self._pose.tolist(), "room_id": recognized[0] if recognized else None,
                "room_from_local": recognized[1].tolist() if recognized else None,
                "state": state, "trusted": local_trusted and state != "ambiguous",
                "local_trusted": local_trusted, "room_trusted": recognized is not None,
                "reason": reason, "residual": residual, "coverage": coverage,
                "anchor_support": anchor_support,
                "epoch": self.epoch, "structure_points": len(self._structure)}

    def _rooms(self, saved_rooms):
        if not isinstance(saved_rooms, dict) or len(saved_rooms) > 8:
            raise ValueError("saved_rooms must contain at most eight structural maps")
        result = {}
        changed = set(self._room_cache) != set(saved_rooms)
        for room_id, value in sorted(saved_rooms.items()):
            if not isinstance(room_id, str) or not room_id or len(room_id) > 200:
                raise ValueError("saved room requires a bounded string ID")
            anchor = value["localization_structure"] if "localization_structure" in value else value["structure"]
            points = np.asarray(anchor, dtype=float)
            if (points.ndim != 2 or points.shape[1] != 3 or len(points) > 50000 or
                    not np.isfinite(points).all() or not (np.abs(points) < 1000).all()):
                raise ValueError("invalid saved structural point map")
            digest = hashlib.sha256(points.tobytes()).digest()
            cached = self._room_cache.get(room_id)
            if cached is None or cached[0] != digest:
                elevated = points[(points[:, 2] > 1.3) & (points[:, 2] < 2.8)]
                cached = digest, _sample(elevated[:, :2], 768)
                changed = True
            result[room_id] = cached
        self._room_cache = result
        if changed:
            self._candidate = self._recognized = None
        return {key: value[1] for key, value in result.items()}

    def update(self, points_body, odometry, epoch, saved_rooms=None):
        points = np.asarray(points_body, dtype=float)
        odometry = np.asarray(odometry, dtype=float)
        if points.ndim != 2 or points.shape[1] != 3 or len(points) > 50000:
            raise ValueError("points_body must be at most 50000 XYZ samples")
        if odometry.shape != (3,) or not np.isfinite(odometry).all():
            raise ValueError("odometry must be finite x/y/yaw")
        if not isinstance(epoch, (str, int)) or isinstance(epoch, bool):
            raise ValueError("epoch must identify one odometry frame")
        if self.epoch != epoch:
            self.reset()
            self.epoch = epoch
        points = points[np.isfinite(points).all(axis=1) & (np.abs(points) < 1000).all(axis=1)].copy()
        points[:, 2] -= self.floor_z_body
        points = points[(points[:, 2] > 1.3) & (points[:, 2] < 2.8)]
        observed = _sample(points[:, :2], 128)
        if not _shape(observed):
            self._recognized = self._candidate = None
            return self._result("uncertain", "Insufficient elevated structure in two spatial directions", local_trusted=False)
        rooms = self._rooms({} if saved_rooms is None else saved_rooms)
        residual, coverage = 0., 1.
        if self._odometry is None:
            self._pose = np.zeros(3)
        else:
            delta = _compose(_inverse(self._odometry), odometry)
            predicted = _compose(self._pose, delta)
            reference = _sample(self._structure[:, :2], 768)
            fit = _icp(observed, reference, predicted, radius=.45, iterations=20)
            if (fit is None or fit["coverage"] < .70 or fit["residual"] > .12 or
                    np.linalg.norm(fit["pose"][:2]-predicted[:2]) > .35 or
                    abs(_wrap(fit["pose"][2]-predicted[2])) > .15):
                self._recognized = self._candidate = None
                return self._result("uncertain", "Scan does not support a bounded odometry correction; start a new local map after sustained loss", local_trusted=False,
                                    residual=fit["residual"] if fit else None, coverage=fit["coverage"] if fit else None)
            self._pose = fit["pose"]
            residual, coverage = fit["residual"], fit["coverage"]
        self._odometry = odometry.copy()
        placed = np.column_stack((_apply(points[:, :2], self._pose), points[:, 2]))
        self._structure = _sample(np.concatenate((self._structure, placed)), self.max_map_points, .10)
        if not rooms:
            return self._result("unknown", "Building an odometry-framed structural map", local_trusted=True, residual=residual, coverage=coverage)
        if any(not _shape(reference) for reference in rooms.values()):
            self._candidate = self._recognized = None
            return self._result("uncertain", "A saved room has insufficient structural support; identity comparison is incomplete", local_trusted=True, residual=residual, coverage=coverage)
        if self._recognized is not None:
            room_id, transform = self._recognized
            support = _anchor_overlap(observed, rooms[room_id], _compose(transform, self._pose))
            if support["accepted"]:
                return self._result("recognized", "A spatially supported overlap retains the confirmed room transform; additional structure is unmapped",
                                    local_trusted=True, residual=support["residual_m"],
                                    coverage=support["query_coverage"], anchor_support=support)
            self._recognized = self._candidate = None
        hypotheses = []
        for room_id, reference in rooms.items():
            for fit in _global_fits(observed, reference):
                hypotheses.append((room_id, fit))
        hypotheses.sort(key=lambda item: item[1]["cost"])
        if not hypotheses:
            self._candidate = None
            return self._result("unknown", "No saved room has a sufficiently supported fit", local_trusted=True, residual=residual, coverage=coverage)
        room_id, best = hypotheses[0]
        for other_room, other in hypotheses[1:]:
            if other_room == room_id and not _separate(best["pose"], other["pose"]):
                continue
            if other["cost"]-best["cost"] <= max(.035, best["cost"]*.20):
                self._candidate = None
                return self._result("ambiguous", "Competing saved rooms or poses fit the same observations", local_trusted=True,
                                    residual=best["residual"], coverage=best["coverage"])
        transform = _compose(best["pose"], _inverse(self._pose))
        fingerprint = hashlib.sha256(np.round(observed, 3).tobytes()).digest()
        prior = self._candidate
        if prior is None or prior["room"] != room_id or _separate(prior["transform"], transform):
            prior = {"room": room_id, "transform": transform, "views": 1,
                     "pose": self._pose.copy(), "fingerprint": fingerprint}
            self._candidate = prior
        elif fingerprint != prior["fingerprint"] and (np.linalg.norm(self._pose[:2]-prior["pose"][:2]) >= .30 or
                                                       abs(_wrap(self._pose[2]-prior["pose"][2])) >= .25):
            prior.update(views=prior["views"]+1, pose=self._pose.copy(), fingerprint=fingerprint)
        if prior["views"] >= self.recognition_views:
            self._recognized = room_id, prior["transform"].copy()
            return self._result("recognized", "Unique structural registration agrees across independent viewpoints", local_trusted=True,
                                residual=best["residual"], coverage=best["coverage"])
        return self._result("unknown", "A saved room candidate needs another independent viewpoint", local_trusted=True,
                            residual=best["residual"], coverage=best["coverage"])
