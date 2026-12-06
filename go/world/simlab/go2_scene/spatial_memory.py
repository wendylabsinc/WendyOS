"""Replay a SimLab RGB-D capture and its perception trial into a persistent 3D map."""

import argparse
import hashlib
import json
import math
import sqlite3
from contextlib import closing
from pathlib import Path

import numpy as np

from .memory_correction import current_revision
from .memory_identity import IDENTITY_SCHEMA, appearance, record_view, resolve_frame
from .memory_packet import load_packet, pack_frame
from .perception_observations import depth_layers

# Coordinates stay in the capture's metre-based world frame. Missing cells are unknown.
CELL_M = 0.1
MAX_RANGE_M = 12
STRIDE = 4
SCHEMA = """
CREATE TABLE IF NOT EXISTS room (room_id TEXT NOT NULL, epoch TEXT NOT NULL, world_frame TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS journal (id TEXT PRIMARY KEY, digest TEXT NOT NULL, packet BLOB NOT NULL);
CREATE TABLE IF NOT EXISTS recording (capture TEXT, trial TEXT, world_frame TEXT, cell_m REAL);
CREATE TABLE IF NOT EXISTS frames (id TEXT PRIMARY KEY, camera TEXT, time_s REAL);
CREATE INDEX IF NOT EXISTS frames_clock ON frames(time_s);
CREATE TABLE IF NOT EXISTS voxels (x INTEGER, y INTEGER, z INTEGER, occupied INTEGER,
    PRIMARY KEY (x,y,z)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS objects (id TEXT PRIMARY KEY, label TEXT, x REAL, y REAL, z REAL,
    state TEXT, score REAL, r INTEGER, g INTEGER, b INTEGER, first_seen_s REAL, last_seen_s REAL,
    uncertainty_m REAL, evidence TEXT, support TEXT);
CREATE TABLE IF NOT EXISTS sightings (frame TEXT, ordinal INTEGER, object_id TEXT, observation TEXT,
    PRIMARY KEY (frame, ordinal)) WITHOUT ROWID;
"""


def calibration(source):
    k = source["intrinsics"]
    lens = np.array([k[name] for name in ("fx", "fy", "cx", "cy")], dtype=float)
    if not np.isfinite(lens).all() or min(lens[:2]) <= 0:
        raise ValueError("invalid camera intrinsics")
    pose = np.asarray(source["world_from_camera"], dtype=float)
    if (
        pose.shape != (4, 4)
        or not np.isfinite(pose).all()
        or not np.allclose(pose[3], [0, 0, 0, 1])
        or not np.allclose(pose[:3, :3].T @ pose[:3, :3], np.eye(3), atol=1e-5)
        or not np.isclose(np.linalg.det(pose[:3, :3]), 1, atol=1e-5)
    ):
        raise ValueError("invalid optical-to-world pose")
    return lens, pose


def unproject(u, v, depth, lens, pose):
    fx, fy, cx, cy = lens
    xyz = np.column_stack(((u - cx) * depth / fx, (v - cy) * depth / fy, depth))
    return np.einsum("ij,kj->ki", pose[:3, :3], xyz) + pose[:3, 3]


def measured_cells(depth, lens, pose, *, occupied_only=False):
    """Traverse sampled rays to their first return. An endpoint wins over a crossing."""
    # Keep every observed surface pixel. Thin surfaces can fall between the
    # subsampled clearing rays, especially when viewed from another camera.
    rows, cols = np.nonzero(np.isfinite(depth) & (depth > 0))
    surfaces = unproject(cols, rows, depth[rows, cols], lens, pose)
    surfaces = surfaces[np.linalg.norm(surfaces - pose[:3, 3], axis=1) <= MAX_RANGE_M]
    hits = np.floor(surfaces / CELL_M).astype(int)
    # Registered LiDAR ranges originate at a separate sensor. A projected
    # endpoint measures occupancy only; it cannot clear the RGB camera ray.
    if occupied_only:
        return [(*row, 1) for row in np.unique(hits, axis=0).tolist()]
    v, u = np.indices(depth[::STRIDE, ::STRIDE].shape) * STRIDE
    z = depth[v, u]
    valid = (z > 0) & np.isfinite(z)
    origin = pose[:3, 3] / CELL_M
    ends = unproject(u[valid], v[valid], z[valid], lens, pose) / CELL_M
    delta = ends - origin
    length = np.linalg.norm(delta, axis=1)
    in_range = length <= MAX_RANGE_M / CELL_M
    delta *= np.minimum(1, MAX_RANGE_M / CELL_M / np.maximum(length, 1e-12))[:, None]
    target = np.floor(origin + delta).astype(int)
    cell = np.tile(np.floor(origin).astype(int), (len(delta), 1))
    step = np.sign(delta).astype(int)
    interval = np.full_like(delta, np.inf)
    np.divide(1, np.abs(delta), out=interval, where=delta != 0)
    boundary = cell + (step > 0)
    crossing = np.full_like(delta, np.inf)
    np.divide(boundary - origin, delta, out=crossing, where=delta != 0)

    if not len(cell):
        return [(*row, 1) for row in np.unique(hits, axis=0).tolist()]

    # Encode the small local traversal box as integers before deduplicating rays.
    lo = np.minimum(cell[0], target.min(axis=0))
    hi = np.maximum(cell[0], target.max(axis=0))
    if len(hits):
        lo = np.minimum(lo, hits.min(axis=0))
        hi = np.maximum(hi, hits.max(axis=0))
    shape = tuple(hi - lo + 1)

    def indices(cells):
        return np.ravel_multi_index((cells - lo).T, shape)

    occupied = np.unique(indices(hits))
    free = [indices(target[~in_range])]
    while len(cell):
        active = np.any(cell != target, axis=1)
        if not active.any():
            break
        cell, target, crossing = cell[active], target[active], crossing[active]
        step, interval = step[active], interval[active]
        free.append(indices(cell))
        crossing[cell == target] = np.inf
        axes = crossing <= crossing.min(axis=1)[:, None] + 1e-12
        cell += step * axes
        np.add(crossing, interval, out=crossing, where=axes)
    free = np.setdiff1d(np.unique(np.concatenate(free)), occupied, assume_unique=True)
    result = []
    for ids, state in ((free, 0), (occupied, 1)):
        coords = np.stack(np.unravel_index(ids, shape), axis=1) + lo
        result.extend((*row, state) for row in coords.tolist())
    return result


def cleared(points, depth, lens, pose):
    """Require valid depth behind most of the previously measured surface patches."""
    if len(points) < 3:
        return False
    local = np.einsum("ji,kj->ki", pose[:3, :3], np.asarray(points) - pose[:3, 3])
    front = local[local[:, 2] > 0]
    fx, fy, cx, cy = lens
    h, w = depth.shape
    pixel = front[:, :2] / front[:, 2:] * [fx, fy] + [cx, cy]
    inside = ((pixel >= 1) & (pixel < [w - 1.5, h - 1.5])).all(axis=1)
    u, v = np.rint(pixel[inside]).astype(int).T
    expected = front[inside, 2]
    clear = np.ones(len(expected), dtype=bool)
    for dy in (-1, 0, 1):
        for dx in (-1, 0, 1):
            sample = depth[v + dy, u + dx]
            clear &= np.isfinite(sample) & (sample > expected + CELL_M)
    return clear.sum() >= 0.8 * len(points)


def surface_details(obs, mask, rgb, depth, lens, pose):
    if mask is None or mask.shape != depth.shape:
        raise ValueError("instance mask and depth dimensions differ")
    # The perception producer places only mask pixels inside the detection box.
    x0, y0 = np.floor(obs["bbox_xyxy"][:2]).astype(int)
    x1, y1 = np.ceil(obs["bbox_xyxy"][2:]).astype(int)
    v, u = np.nonzero(mask[y0:y1, x0:x1])
    v, u = v + y0, u + x0
    z = depth[v, u]
    valid = np.isfinite(z) & (z > 0)
    u, v, z = u[valid], v[valid], z[valid]
    if not len(z):
        raise ValueError("placed observation has no valid masked depth")
    if obs["geometry"] == "masked_lidar":
        layers, main = depth_layers(z)
        keep = layers[main]
        if len(keep) < max(5, .65 * len(z)) or len(keep) != obs["support_pixels"]:
            raise ValueError("masked LiDAR support differs from registered range evidence")
        optical = unproject(u[keep], v[keep], z[keep], lens, np.eye(4))
        estimate = pose[:3, :3] @ np.median(optical, axis=0) + pose[:3, 3]
        if not np.allclose(estimate, obs["position_m"], atol=1e-5, rtol=1e-7):
            raise ValueError("masked LiDAR position differs from registered range evidence")
    else:
        mid = np.median(z)
        keep = np.abs(z - mid) <= max(0.08, 0.05 * mid)
    u, v, z = u[keep], v[keep], z[keep]
    if not len(z):
        raise ValueError("placed observation has no consistent depth")
    color = np.median(rgb[v, u], axis=0).astype(int).tolist()
    take = np.linspace(0, len(z) - 1, min(len(z), 32), dtype=int)
    support = unproject(u[take], v[take], z[take], lens, pose)
    return color, json.dumps(support.tolist(), allow_nan=False), appearance(rgb[v, u])


def apply_frame(db, source, observations, rgb, depth, masks):
    fid, at = source["id"], source["time_s"]
    db.execute("INSERT INTO frames VALUES (?,?,?)", (fid, source["camera"], at))
    k = source["intrinsics"]
    shape = (k["height"], k["width"])
    if rgb.shape[:2] != shape or (depth is not None and depth.shape != shape):
        raise ValueError("RGB or depth dimensions differ from calibration")
    placed = depth is not None and source.get("world_from_camera") is not None
    clear_ids = set()
    sparse = source.get("range_source") == "projected_robot_lidar"
    if sparse and depth is not None and (depth.dtype != np.float32 or not np.isfinite(depth).all() or (depth < 0).any()):
        raise ValueError("registered LiDAR depth must be nonnegative finite float32 optical metres")
    if placed:
        lens, pose = calibration(source)
        db.executemany(
            "INSERT OR REPLACE INTO voxels VALUES (?,?,?,?)", measured_cells(depth, lens, pose, occupied_only=sparse)
        )
    if placed and not sparse:
        for oid, support in db.execute(
            "SELECT id,support FROM objects WHERE state='last_seen' AND last_seen_s < ?", (at,)
        ):
            if cleared(json.loads(support), depth, lens, pose):
                clear_ids.add(oid)

    details = []
    for obs, mask in zip(observations, masks, strict=True):
        if (obs["camera"], obs["captured_at_s"], obs["evidence"]) != (
            source["camera"],
            at,
            source["rgb"],
        ):
            raise ValueError("observation does not match capture frame")
        if obs["geometry"] in ("masked_depth", "masked_lidar"):
            if sparse != (obs["geometry"] == "masked_lidar"):
                raise ValueError("observation geometry differs from frame range source")
            if not placed:
                raise ValueError("placed observation requires registered depth")
            details.append(surface_details(obs, mask, rgb, depth, lens, pose))
        else:
            details.append((None, None, None))

    matches = resolve_frame(db, source, observations, [d[2] for d in details], clear_ids)
    for i, ((oid, candidates), obs, (color, support, _)) in enumerate(
        zip(matches, observations, details, strict=True)
    ):
        sighting = dict(obs, object_id=oid, candidate_ids=candidates)
        db.execute(
            "INSERT INTO sightings VALUES (?,?,?,?)",
            (fid, i, oid, json.dumps(sighting, allow_nan=False)),
        )
        if oid is None:
            continue
        clear_ids.discard(oid)
        db.execute(
            """INSERT INTO objects VALUES (?,?,?,?,?,'last_seen',?,?,?,?,?,?,?,?,?)
            ON CONFLICT(id) DO UPDATE SET label=excluded.label, x=excluded.x, y=excluded.y,
            z=excluded.z, state=excluded.state, score=excluded.score, r=excluded.r,
            g=excluded.g, b=excluded.b, last_seen_s=excluded.last_seen_s,
            uncertainty_m=excluded.uncertainty_m, evidence=excluded.evidence, support=excluded.support""",
            (
                oid,
                obs["label"],
                *obs["position_m"],
                obs["score"],
                *color,
                at,
                at,
                obs["uncertainty_m"],
                obs["evidence"],
                support,
            ),
        )
    db.executemany("UPDATE objects SET state='cleared' WHERE id=?", [(oid,) for oid in clear_ids])


class RoomMemory:
    """One writer session using one registered room and coordinate epoch."""

    def __init__(self, database, room_id, epoch, world_frame="MuJoCo room, metres, +Z up"):
        self.database = database
        self.binding = (room_id, epoch, world_frame)
        if not all(isinstance(key, str) and key for key in self.binding):
            raise ValueError("expected a room, coordinate epoch and world frame")

    def __enter__(self):
        self.db = sqlite3.connect(self.database, timeout=30)
        try:
            self.db.executescript(SCHEMA + IDENTITY_SCHEMA)
            with self.db:
                self.db.execute("BEGIN IMMEDIATE")
                bound = self.db.execute("SELECT * FROM room").fetchone()
                if bound is None:
                    if self.db.execute("SELECT 1 FROM frames LIMIT 1").fetchone():
                        raise ValueError(
                            "open this older room with its original capture and trial to resume"
                        )
                    self.db.execute("INSERT INTO room VALUES (?,?,?)", self.binding)
                elif bound != self.binding:
                    raise ValueError("database belongs to a different room, epoch or coordinate frame")
                self.revision = current_revision(self.db)
            return self
        except BaseException:
            self.db.close()
            raise

    def __exit__(self, *exc):
        self.db.close()

    def ingest(self, capture, trial, source, observations):
        """Commit immutable camera evidence and its derived state together."""
        packet = pack_frame(capture, trial, source, observations)
        digest = hashlib.sha256(packet).hexdigest()
        with self.db:
            self.db.execute("BEGIN IMMEDIATE")
            previous = self.db.execute(
                "SELECT digest FROM journal WHERE id=?", (source["id"],)
            ).fetchone()
            if previous is not None:
                if previous[0] != digest:
                    raise ValueError(f"conflicting delivery for frame {source['id']}")
                return False
            if self.revision != current_revision(self.db):
                raise ValueError("pose revision changed; reopen with updated camera registration")
            latest = self.db.execute("SELECT max(time_s) FROM frames").fetchone()[0]
            if latest is not None and source["time_s"] < latest:
                raise ValueError("new frames must arrive in capture order")
            apply_frame(self.db, *load_packet(packet))
            self.db.execute("INSERT INTO journal VALUES (?,?,?)", (source["id"], digest, packet))
        return True


def _registered_ranges(frame):
    if frame.get("depth_sha256") is not None:
        raise ValueError("LiDAR comparison frame includes dense depth")
    path, digest = frame.get("registered_depth"), frame.get("registered_depth_sha256")
    status = frame.get("range_status")
    if status == "projected":
        if frame["world_from_camera"] is None or not path or not digest:
            raise ValueError("missing projected LiDAR depth evidence")
        return {"registered_depth": path, "registered_depth_sha256": digest}
    if status not in ("missing_camera_pose", "missing_lidar_pose", "no_fresh_scan") or path or digest:
        raise ValueError("inconsistent LiDAR range evidence")
    return {}


def _comparison_source(source, frame, mode):
    if mode not in ("exact_dense", "estimated_dense", "estimated_lidar"):
        raise ValueError(f"unknown comparison mode: {mode}")
    pose_source = "simulator_at_exposure"
    if mode != "exact_dense":
        pose_source = "interpolated_odometry" if source["camera"] == "go2_front" else "surveyed_fixed"
    sparse = mode == "estimated_lidar"
    range_source = "projected_robot_lidar" if sparse else "simulated_dense_optical_z"
    if (frame.get("pose_source") != pose_source or frame.get("range_source") != range_source
            or "world_from_camera" not in frame):
        raise ValueError("comparison frame lacks the selected pose or range evidence")
    pose = frame["world_from_camera"]
    if frame.get("pose_status") != ("unavailable" if pose is None else "resolved"):
        raise ValueError("inconsistent comparison pose status")
    source.update(world_from_camera=pose, pose_source=pose_source, range_source=range_source)
    for key in ("pose_time_s", "scan_time_s", "range_status"):
        if key in frame:
            source[key] = frame[key]
    if pose is not None:
        calibration(source)
    if sparse:
        source.pop("depth", None)
        source.pop("depth_sha256", None)
        source.update(_registered_ranges(frame))
    elif (frame.get("range_status") != ("available" if source.get("depth") else "missing")
          or bool(source.get("depth")) != bool(frame.get("depth_sha256"))):
        raise ValueError("missing dense comparison depth evidence")


def _verified_source(source, frame, mode):
    source = dict(source)
    if mode is not None:
        _comparison_source(source, frame, mode)
    elif "pose_source" in frame or "range_source" in frame:
        raise ValueError("comparison frame lacks its geometry mode")
    for key in ("rgb_sha256", "depth_sha256"):
        if frame.get(key):
            if source.get(key) and source[key] != frame[key]:
                raise ValueError("trial media digest differs from capture")
            source[key] = frame[key]
    return source


def _archive_legacy(db, capture, trial, sources, frames):
    """Retain the old map and IDs; add its evidence journal from the bound trial."""
    stored = [row[0] for row in db.execute("SELECT id FROM frames ORDER BY rowid")]
    if stored != [s["id"] for s in sources[: len(stored)]]:
        raise ValueError("stored frames differ from original capture")
    views = {}
    for source, frame in zip(sources[: len(stored)], frames[: len(stored)], strict=True):
        packet = pack_frame(capture, trial, source, frame["observations"])
        _, observations, rgb, depth, masks = load_packet(packet)
        fid = source["id"]
        saved = {}
        for oid, encoded in db.execute(
            "SELECT object_id,observation FROM sightings WHERE frame=?", (fid,)
        ):
            if oid:
                obs = json.loads(encoded)
                saved[obs["label"], tuple(obs["bbox_xyxy"])] = oid
        for i, obs in enumerate(observations):
            oid = saved.get((obs["label"], tuple(obs["bbox_xyxy"])))
            if not oid:
                continue
            if oid not in views:
                db.execute("INSERT INTO birth_ids VALUES (?,?,?)", (fid, i, oid))
                views[oid] = {}
            lens, pose = calibration(source)
            _, _, descriptor = surface_details(obs, masks[i], rgb, depth, lens, pose)
            record_view(db, oid, views[oid], source["camera"], obs, descriptor)
        db.execute(
            "INSERT INTO journal VALUES (?,?,?)", (fid, hashlib.sha256(packet).hexdigest(), packet)
        )


def _prepare_replay(database, room_binding, binding, capture, trial, sources, frames):
    with closing(sqlite3.connect(database, timeout=30)) as db:
        db.executescript(SCHEMA + IDENTITY_SCHEMA)
        with db:
            db.execute("BEGIN IMMEDIATE")
            previous = db.execute("SELECT * FROM recording").fetchone()
            if previous is not None and previous != binding:
                raise ValueError("database belongs to a different capture or perception trial")
            room = db.execute("SELECT * FROM room").fetchone()
            if room is not None and room != room_binding:
                raise ValueError("different room or coordinate epoch")
            if room is None:
                if previous is not None:
                    _archive_legacy(db, capture, trial, sources, frames)
                db.execute("INSERT INTO room VALUES (?,?,?)", room_binding)
            if previous is None:
                db.execute("INSERT INTO recording VALUES (?,?,?,?)", binding)


def replay(capture, trial, database, limit=None):
    """Commit each frame once. A limit replays a prefix of the same immutable trial."""
    capture, trial = Path(capture), Path(trial)
    manifest = (capture / "frames.json").read_bytes()
    report_bytes = (trial / "observations.json").read_bytes()
    recording, report = json.loads(manifest), json.loads(report_bytes)
    digest = hashlib.sha256(manifest).hexdigest()
    if (
        recording["version"] != 1
        or report["schema"] != "wendy.simlab.perception.v1"
        or report["origin"] != "simulated"
        or report["capture_sha256"] != digest
    ):
        raise ValueError("trial does not match SimLab capture")
    sources, frames = recording["frames"], report["frames"]
    if len(sources) != len(frames) or limit is not None and limit < 0:
        raise ValueError("invalid frame count")
    seen = set()
    last_time = -math.inf
    for source, frame in zip(sources, frames, strict=True):
        if any(source[k] != frame[k] for k in ("id", "time_s", "camera", "rgb")):
            raise ValueError("trial frame does not match capture")
        time = source["time_s"]
        if source["id"] in seen or not math.isfinite(time) or time < last_time:
            raise ValueError("capture frame IDs must be unique and times monotonic")
        seen.add(source["id"])
        last_time = time
    sources = [_verified_source(source, frame, report.get("mode"))
               for source, frame in zip(sources, frames, strict=True)]
    binding = (digest, hashlib.sha256(report_bytes).hexdigest(), recording["world_frame"], CELL_M)
    room_binding = (
        recording.get("room_id") or recording.get("scene_sha256") or digest,
        recording.get("epoch") or digest,
        recording["world_frame"],
    )
    _prepare_replay(database, room_binding, binding, capture, trial, sources, frames)
    applied = 0
    with RoomMemory(database, *room_binding) as memory:
        for source, frame in zip(sources[:limit], frames[:limit], strict=True):
            applied += memory.ingest(capture, trial, source, frame["observations"])
    return applied


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--capture", type=Path, required=True)
    parser.add_argument("--trial", type=Path, required=True)
    parser.add_argument("--database", type=Path, required=True)
    parser.add_argument("--limit", type=int, help="replay the first N frames")
    args = parser.parse_args()
    count = replay(args.capture, args.trial, args.database, args.limit)
    print(f"Applied {count} new frames to {args.database}")


if __name__ == "__main__":
    main()
