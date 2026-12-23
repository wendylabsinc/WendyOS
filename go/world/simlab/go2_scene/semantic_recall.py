"""Recall the tan floor box from a recorded Go2 survey using RGB-D and LiDAR odometry."""

import argparse
import json
import sqlite3
import tempfile
from contextlib import closing
from pathlib import Path

from .memory_correction import correct_poses
from .perception_comparison import replay_trials
from .perception_localization import revise_camera_poses
from .perception_models import load_models
from .perception_trial import run_trial
from .spatial_memory import replay


def recall_floor_box(database):
    """Choose a repeatedly seen low box with tan masked pixels in the corrected map."""
    with closing(sqlite3.connect(database.resolve().as_uri() + "?mode=ro", uri=True)) as db:
        db.row_factory = sqlite3.Row
        # Room z is measured from the floor in metres. Resolve the request using
        # median masked colour, repeated sightings and measured surface samples
        # within one map voxel of the floor. Low shelves can share the same colour.
        candidates = db.execute("""
            SELECT o.*, count(DISTINCT s.frame) AS exposures
            FROM objects o JOIN sightings s ON s.object_id = o.id
            WHERE label='box' AND state='last_seen' AND z BETWEEN 0 AND 0.55
              AND r > 75 AND r > g*1.13 AND g > b*1.15
              AND (SELECT count(*) FROM json_each(o.support)
                   WHERE json_extract(value,'$[2]') BETWEEN -0.1 AND 0.1) >= 2
            GROUP BY o.id HAVING count(DISTINCT s.frame) >= 2
        """).fetchall()
        if len(candidates) != 1:
            raise ValueError(f"expected one repeatedly observed tan floor box, found {len(candidates)}")
        box = candidates[0]
        witnesses = db.execute("""
            SELECT f.id, f.time_s, f.camera
            FROM frames f JOIN sightings s ON f.id=s.frame WHERE s.object_id=?
            GROUP BY f.id ORDER BY f.time_s, f.id
        """, (box["id"],)).fetchall()
        return {
            "query": "tan floor box",
            "target_id": box["id"],
            "label": box["label"],
            "position_m": [box[key] for key in ("x", "y", "z")],
            "position_kind": "point on the visible surface",
            "rgb": [box[key] for key in ("r", "g", "b")],
            "uncertainty_m": box["uncertainty_m"],
            "first_seen_s": box["first_seen_s"],
            "last_seen_s": box["last_seen_s"],
            "sightings": len(witnesses),
            "cameras": sorted({row["camera"] for row in witnesses}),
            "evidence": box["evidence"],
            "frames": [dict(row) for row in witnesses],
            "frame_count": db.execute("SELECT count(*) FROM frames").fetchone()[0],
            "object_count": db.execute("SELECT count(*) FROM objects").fetchone()[0],
            "occupied_voxels": db.execute("SELECT count(*) FROM voxels WHERE occupied=1").fetchone()[0],
        }


def semantic_recall(capture, output, device="cpu"):
    capture, output = Path(capture).resolve(), Path(output).resolve()
    if output.exists():
        raise FileExistsError(f"choose a new output directory: {output}")
    manifest = json.loads((capture / "frames.json").read_text())
    if not manifest.get("sensors"):
        raise ValueError("capture must include recorded odometry and LiDAR; pass --sensor-seed to capture")
    output.parent.mkdir(parents=True, exist_ok=True)
    # Staging beside the final directory preserves relative media references.
    with tempfile.TemporaryDirectory(dir=output.parent, prefix=".semantic-") as temp:
        work = Path(temp)
        print("Detecting boxes and segmenting their camera pixels", flush=True)
        raw = work / "detections"
        run_trial(capture, raw, load_models(device=device), ["box"])
        geometries = replay_trials(capture, raw, work / "geometry")
        # Persist only the variant that uses camera calibration and capture-time
        # odometry. The simulator pose comparison is separate from this query.
        mode = "estimated_dense"
        surfaces = work / "geometry" / mode
        database = work / "room.sqlite"
        print("Integrating masked RGB-D observations into the room database", flush=True)
        replay(capture, surfaces, database)
        revised, localization = revise_camera_poses(capture / manifest["sensors"], geometries[mode]["frames"])
        with closing(sqlite3.connect(database)) as db:
            room_id, epoch = db.execute("SELECT room_id,epoch FROM room").fetchone()
        correct_poses(database, room_id=room_id, epoch=epoch, revision=1, poses=revised)
        (work / "localization.json").write_text(json.dumps(localization, indent=2, allow_nan=False) + "\n")
        recall = recall_floor_box(database)
        recall["room_id"] = room_id
        recall["epoch"] = epoch
        recall["pose_revision"] = 1
        recall["models"] = geometries[mode]["models"]
        (work / "recall.json").write_text(json.dumps(recall, indent=2, allow_nan=False) + "\n")
        work.rename(output)
    return recall


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--capture", type=Path, required=True, help="Go2 RGB-D capture with sensors.npz")
    parser.add_argument("--out", type=Path, required=True, help="new directory for masks, room.sqlite and recall.json")
    parser.add_argument("--device", default="cpu", help="inference device for Grounding DINO and SAM 3")
    args = parser.parse_args()
    recall = semantic_recall(args.capture, args.out, args.device)
    print(f"Recalled {recall['target_id']} from {recall['sightings']} sightings at {recall['position_m']}")


if __name__ == "__main__":
    main()
