"""Assign durable room IDs from measured geometry and masked appearance, one view at a time."""

import hashlib
import json
import math
from collections import Counter
from dataclasses import dataclass

import numpy as np

IDENTITY_SCHEMA = """
CREATE TABLE IF NOT EXISTS identity_appearance (
    id TEXT PRIMARY KEY, descriptor TEXT NOT NULL
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS birth_ids (
    frame TEXT, ordinal INTEGER, id TEXT NOT NULL, PRIMARY KEY (frame, ordinal)
) WITHOUT ROWID;
"""


def appearance(pixels):
    """A masked colour histogram. Two well-separated colours can support a relocation."""
    pixels = np.asarray(pixels)
    if pixels.ndim != 2 or pixels.shape[1] != 3 or pixels.dtype != np.uint8 or not len(pixels):
        raise ValueError("appearance requires nonempty RGB8 pixels")
    bins = pixels.astype(int) // 64
    indices = bins @ [16, 4, 1]
    counts = np.bincount(indices, minlength=64)
    occupied = np.flatnonzero(counts >= max(8, 0.12 * len(pixels)))
    colors = np.column_stack(np.unravel_index(occupied, (4, 4, 4)))
    marked = any(
        np.max(np.abs(colors[j + 1 :] - color), initial=0) >= 2 for j, color in enumerate(colors)
    )
    return {"histogram": (counts / len(pixels)).tolist(), "marked": marked}


def difference(a, b):
    # Total variation (fraction of pixels that would need to change colour bins).
    return 0.5 * sum(abs(x - y) for x, y in zip(a["histogram"], b["histogram"], strict=True))


@dataclass
class Instance:
    id: str
    label: str
    position: tuple
    radius: float
    last_seen: float
    state: str
    views: dict


def new_id(source, obs):
    # Pixel coordinates survive a corrected camera pose and detector iteration order.
    key = json.dumps([source["id"], obs["label"], obs["bbox_xyxy"]], allow_nan=False)
    return "room-" + hashlib.sha256(key.encode()).hexdigest()[:24]


def record_view(db, oid, views, camera, obs, descriptor):
    """Update this ID's latest surface and appearance for one camera."""
    views[camera] = {
        "position": obs["position_m"],
        "radius": obs["uncertainty_m"],
        "appearance": descriptor,
    }
    db.execute(
        "INSERT OR REPLACE INTO identity_appearance VALUES (?,?)",
        (oid, json.dumps(views, allow_nan=False)),
    )


def resolve_frame(db, source, observations, appearances, cleared_ids):
    """Return (room ID, unresolved room candidates) for each simultaneous detection.

    The caller commits all appearances, sightings and object positions in one transaction.
    Detector IDs are ephemeral across processes. Only measured instances may acquire a room ID.
    """
    result = [(None, []) for _ in observations]
    rows = db.execute("""SELECT o.id,o.label,o.x,o.y,o.z,o.uncertainty_m,o.last_seen_s,o.state,
                                a.descriptor
                         FROM objects o LEFT JOIN identity_appearance a ON a.id=o.id ORDER BY o.id""")
    objects = {}
    for oid, label, x, y, z, radius, seen, state, desc in rows:
        views = json.loads(desc) if desc else {}
        if isinstance(views.get("histogram"), list):  # Initial single-view format.
            views = {"": {"position": (x, y, z), "radius": radius, "appearance": views}}
        objects[oid] = Instance(oid, label, (x, y, z), radius, seen, state, views)
    previous = db.execute(
        "SELECT max(time_s) FROM frames WHERE camera=? AND time_s < ?",
        (source["camera"], source["time_s"]),
    ).fetchone()[0]
    if previous is None:
        previous = -math.inf
    placed = [
        i
        for i, (obs, feature) in enumerate(zip(observations, appearances, strict=True))
        if feature is not None and obs.get("geometry") in ("masked_depth", "masked_lidar")
    ]
    local, remote = {}, {}
    for i in placed:
        obs, feature = observations[i], appearances[i]
        nearby, marked, missed = [], [], []
        for obj in objects.values():
            if obj.label != obs["label"]:
                continue
            # Preserve one surface patch per camera. A mobile and a fixed camera may
            # observe different faces and colours of one object.
            patches = list(obj.views.values()) or [
                {"position": obj.position, "radius": obj.radius, "appearance": None}
            ]
            close = False
            similar = []
            for patch in patches:
                descriptor = patch["appearance"]
                delta = difference(feature, descriptor) if descriptor else None
                if delta is not None and delta <= 0.1:
                    similar.append(descriptor)
                gate = min(0.75, max(0.10, obs["uncertainty_m"] + patch["radius"]))
                uninterrupted = obj.last_seen >= previous
                if math.dist(obs["position_m"], patch["position"]) <= gate and (
                    uninterrupted or delta is None or delta <= 0.2
                ):
                    close = True
            if close and obj.state != "cleared" and obj.id not in cleared_ids:
                nearby.append(obj)
            if similar and obj.last_seen < previous:
                missed.append(obj)
            if feature["marked"] and any(desc["marked"] for desc in similar):
                marked.append(obj)
        # If both twins vanished for a camera observation, returning to the same two
        # positions is compatible with either permutation. A local match alone cannot
        # restore identity. Keep the uncertainty across subsequent frames.
        if any(obj in missed for obj in nearby) and len(missed) > 1:
            nearby = list({obj.id: obj for obj in nearby + missed}.values())
        local[i] = sorted(obj.id for obj in nearby)
        remote[i] = marked

    # A local one-to-one match takes priority: a similar object visible elsewhere
    # in this frame cannot also be the relocated item.
    local_claims = Counter(oid for candidates in local.values() for oid in candidates)
    reserved = set()
    for i, candidates in local.items():
        if len(candidates) == 1 and local_claims[candidates[0]] == 1:
            result[i] = (candidates[0], [])
            reserved.add(candidates[0])
        elif candidates:
            result[i] = (None, candidates)

    distant = {i: [obj for obj in remote[i] if obj.id not in reserved] for i in placed if not local[i]}
    remote_claims = Counter(obj.id for candidates in distant.values() for obj in candidates)
    for i, candidates in distant.items():
        if len(candidates) == 1:
            obj = candidates[0]
            vacated = obj.state == "cleared" or obj.id in cleared_ids
            if vacated and remote_claims[obj.id] == 1 and obj.id not in local_claims:
                result[i] = (obj.id, [])
                continue
        if candidates:
            result[i] = (None, sorted(obj.id for obj in candidates))
        else:
            birth = db.execute(
                "SELECT id FROM birth_ids WHERE frame=? AND ordinal=?", (source["id"], i)
            ).fetchone()
            result[i] = (birth[0] if birth else new_id(source, observations[i]), [])

    # Identical duplicate detections in a single frame are never independent evidence.
    counts = Counter(oid for oid, _ in result if oid)
    for i in placed:
        oid, _ = result[i]
        if oid and counts[oid] > 1:
            result[i] = (None, [])
        elif oid:
            # A confirmed move starts a new set of local surface patches. Historical
            # locations stay in the sighting records and cannot attract new instances.
            views = dict(objects[oid].views) if oid in reserved else {}
            record_view(db, oid, views, source["camera"], observations[i], appearances[i])
    return result
