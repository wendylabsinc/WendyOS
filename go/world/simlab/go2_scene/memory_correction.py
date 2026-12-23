"""Rebuild a SimLab room map using revised capture-time camera poses."""

import argparse
import hashlib
import json
import sqlite3
from contextlib import closing
from pathlib import Path

import numpy as np


def current_revision(db):
    """Return zero until the first committed correction for this room."""
    if db.execute(
        "SELECT 1 FROM sqlite_master WHERE type='table' AND name='pose_revisions'"
    ).fetchone():
        return db.execute("SELECT COALESCE(MAX(revision), 0) FROM pose_revisions").fetchone()[0]
    return 0


def _replace_pose(source, observations, new_pose):
    from .spatial_memory import calibration

    if source.get("world_from_camera") is None:
        raise ValueError(f"frame {source['id']} has no registered camera pose to correct")
    _, original = calibration(source)
    source = dict(source, world_from_camera=new_pose)
    _, revised = calibration(source)
    # Every stored position is expressed in the *original* world frame of this
    # measurement. Go back through its own optical frame, including translation.
    corrected = []
    for obs in observations:
        if obs.get("position_m") is not None:
            optical = original[:3, :3].T @ (np.asarray(obs["position_m"]) - original[:3, 3])
            point = revised[:3, :3] @ optical + revised[:3, 3]
            obs = dict(obs, position_m=point.tolist())
        corrected.append(obs)
    return source, corrected


def correct_poses(database, *, room_id, epoch, revision, poses):
    """Commit consecutive pose revisions. Each patch supplies absolute poses for known frames."""
    from .spatial_memory import apply_frame, load_packet

    if type(revision) is not int or revision < 1:
        raise ValueError("expected a positive integer pose revision")
    if not isinstance(poses, dict) or not poses or not all(isinstance(k, str) and k for k in poses):
        raise ValueError("expected optical-to-world poses keyed by capture frame ID")
    normalized = {key: np.asarray(value, dtype=float).tolist() for key, value in poses.items()}
    encoded = json.dumps(normalized, allow_nan=False, sort_keys=True, separators=(",", ":"))
    uri = Path(database).resolve().as_uri() + "?mode=rw"
    with closing(sqlite3.connect(uri, uri=True)) as db, db:
        db.execute("BEGIN IMMEDIATE")
        if db.execute("SELECT room_id,epoch FROM room").fetchall() != [(room_id, epoch)]:
            raise ValueError("localization correction belongs to a different room or coordinate epoch")
        db.execute(
            "CREATE TABLE IF NOT EXISTS pose_revisions(revision INTEGER PRIMARY KEY, poses TEXT NOT NULL)"
        )
        latest = current_revision(db)
        if revision == latest:
            previous = db.execute(
                "SELECT poses FROM pose_revisions WHERE revision=?", (revision,)
            ).fetchone()
            if json.loads(previous[0]) == normalized:
                return False
            raise ValueError("conflicting changes for the same pose revision")
        if revision != latest + 1:
            raise ValueError(f"expected pose revision {latest + 1}")
        for frame in normalized:
            if not db.execute("SELECT 1 FROM journal WHERE id=?", (frame,)).fetchone():
                raise ValueError(f"unknown frame in pose correction: {frame}")
        if db.execute("SELECT id FROM frames EXCEPT SELECT id FROM journal LIMIT 1").fetchone():
            raise ValueError("frame evidence journal is incomplete")
        db.execute("INSERT INTO pose_revisions VALUES (?,?)", (revision, encoded))
        corrected = {}
        for (patch,) in db.execute("SELECT poses FROM pose_revisions ORDER BY revision"):
            corrected.update(json.loads(patch))
        # A corrected ray can change earlier free/occupied votes and subsequent
        # clearing/association. Replay in original commit order, including frames
        # without a revised pose, inside the same transaction as the revision.
        for table in ("sightings", "identity_appearance", "objects", "voxels", "frames"):
            db.execute(f"DELETE FROM {table}")
        for frame, digest, blob in db.execute("SELECT id,digest,packet FROM journal ORDER BY rowid"):
            if hashlib.sha256(blob).hexdigest() != digest:
                raise ValueError(f"journal evidence differs for frame {frame}")
            source, observations, rgb, depth, masks = load_packet(blob)
            if source["id"] != frame:
                raise ValueError(f"journal frame identity differs for {frame}")
            if frame in corrected:
                source, observations = _replace_pose(source, observations, corrected[frame])
            apply_frame(db, source, observations, rgb, depth, masks)
    return True


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--database", required=True, type=Path)
    parser.add_argument("--room", required=True)
    parser.add_argument("--epoch", required=True)
    parser.add_argument("--revision", required=True, type=int)
    parser.add_argument(
        "--poses",
        required=True,
        type=Path,
        help="JSON object mapping frame IDs to revised 4x4 optical-to-world transforms",
    )
    args = parser.parse_args()
    changed = correct_poses(
        args.database,
        room_id=args.room,
        epoch=args.epoch,
        revision=args.revision,
        poses=json.loads(args.poses.read_text()),
    )
    print(f"Pose revision {args.revision} {'applied' if changed else 'already applied'}")


if __name__ == "__main__":
    main()
