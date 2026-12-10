"""Record a room, recall the tan box, and send a deployed Go2 back to it."""

import argparse
import hashlib
import json
import shutil
import signal
import sqlite3
import subprocess
import sys
import tempfile
from contextlib import closing
from pathlib import Path

from .approach_trial import APP, MODEL, REPO, trial
from .entities import write_json
from .recording_replay import lookup_world_xy, replay_recording

HERE = Path(__file__).resolve().parent


def recorded_target(bundle, scene):
    manifest = (bundle / "capture/frames.json").read_bytes()
    capture = json.loads(manifest)
    recording = json.loads((bundle / "recording/receipt.json").read_text())
    recall = json.loads((bundle / "semantic/recall.json").read_text())
    scene_hash = hashlib.sha256(scene.read_bytes()).hexdigest()
    epoch = hashlib.sha256(manifest).hexdigest()
    if (scene_hash != capture["scene_sha256"] or recall["room_id"] != scene_hash
            or recording["capture_sha256"] != epoch or recall["epoch"] != epoch
            or not recording["replay_verified"]):
        raise ValueError("the replay, remembered target and revisit must belong to the same survey and room")
    database = bundle / "semantic/room.sqlite"
    with closing(sqlite3.connect(database.resolve().as_uri() + "?mode=ro", uri=True)) as db:
        stored = db.execute("SELECT x,y,z FROM objects WHERE id=? AND state='last_seen'",
                            (recall["target_id"],)).fetchone()
        binding = db.execute("SELECT room_id,epoch FROM room").fetchone()
    if binding != (scene_hash, epoch) or stored is None or list(stored) != recall["position_m"]:
        raise ValueError("target no longer matches the saved spatial memory")
    lookup = lookup_world_xy(bundle / "recording", *stored[:2])
    # The remembered surface of this floor box intersects the survey scan plane.
    # Other object types require a different test of the available 3D evidence.
    if not lookup["matches_replay"] or lookup["state"] != "occupied" or lookup["replay_geom"] is None:
        raise ValueError("the recorded LiDAR plane does not corroborate the recalled box")
    target = {"target_id": recall["target_id"], "position_m": list(stored)}
    return target, {"scene_sha256": scene_hash, "capture_sha256": epoch, "query": recall["query"],
                    "target": target, "lidar_lookup": lookup}


def revisit(bundle, scene, config, model=MODEL):
    target, handoff = recorded_target(bundle, scene)
    write_json(bundle / "handoff.json", handoff)
    print(f"Recalled {target['target_id']} at {target['position_m']}; starting scene:go2", flush=True)
    with tempfile.TemporaryDirectory(prefix="wendy-memory-mission-") as workspace:
        cli = Path(workspace) / "wendy"
        subprocess.run(["go", "build", "-o", cli, "./go/cmd/wendy"], cwd=REPO, check=True)
        subprocess.run([cli, "project", "validate", APP], check=True)
        result = trial(cli, scene, config, bundle / "approach", "qwen", "original", model,
                       target=target, initial_yaw_deg=45.)
    if (bundle / "approach/trajectory.npz").is_file():
        from .replay.build import build
        build(scene, bundle / "approach/trajectory.npz", bundle / "approach/replay.html")
    return result


def present(bundle):
    from .memory_demo_view import build_view
    target = json.loads((bundle / "handoff.json").read_text())["target"]
    replay = bundle / "approach/replay.html"
    return build_view(bundle, bundle / "capture", bundle / "semantic/geometry/estimated_dense", bundle / "semantic/room.sqlite",
                      bundle / "approach", target_id=target["target_id"], recording=bundle / "recording/receipt.json",
                      replay=replay if replay.is_file() else None)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--scene", type=Path, required=True, help="prepared Go2 room with a LiDAR mount")
    parser.add_argument("--out", type=Path, required=True, help="new output directory")
    parser.add_argument("--perception-python", default=sys.executable,
                        help="Python with the Grounding DINO and SAM 3 dependencies")
    parser.add_argument("--entities", type=Path, default=HERE / "entities.json")
    parser.add_argument("--model", default=MODEL, help="local Ollama vision model for the revisit")
    args = parser.parse_args()
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    scene = args.scene.expanduser().resolve(strict=True)
    bundle = args.out.expanduser().resolve()
    bundle.mkdir(parents=True, exist_ok=False)
    subprocess.run([sys.executable, HERE / "perception_capture.py", "--scene", scene,
                    "--out", bundle / "capture", "--sensor-seed", "19"], check=True)
    replay_recording(bundle / "capture", bundle / "recording")
    subprocess.run([args.perception_python, "-m", "go.world.simlab.go2_scene.semantic_recall",
                    "--capture", bundle / "capture", "--out", bundle / "semantic"], cwd=REPO, check=True)
    result = revisit(bundle, scene, args.entities.expanduser().resolve(), args.model)
    if result["passed"] and shutil.which("ffmpeg"):
        subprocess.run([sys.executable, "-m", "go.world.simlab.go2_scene.memory_demo_movie",
                        "--bundle", bundle, "--scene", scene], cwd=REPO, check=True)
    if result.get("steps"):
        present(bundle)
    else:
        print(f"Approach failed: {result.get('error', 'no camera decisions')}", file=sys.stderr)
        print(bundle / "approach/index.html")
        return 1
    print(bundle / "index.html", flush=True)
    return 0 if result["passed"] else 1


if __name__ == "__main__":
    sys.exit(main())
