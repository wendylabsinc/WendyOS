"""Build an offline replay from the recordings, memory and commands of one Go2 mission."""

import argparse
import base64
import hashlib
import io
import json
import sqlite3
from contextlib import closing
from pathlib import Path
from urllib.parse import quote

import numpy as np
from PIL import Image, ImageDraw

from .memory_packet import load_packet, media
from .spatial_memory import CELL_M


def encode_image(image, format):
    stream = io.BytesIO()
    image.save(stream, format, **({"quality": 89} if format == "JPEG" else {}))
    return f"data:image/{format.lower()};base64," + base64.b64encode(stream.getvalue()).decode("ascii")


def recorded_frames(db, manifest, perception, target_id):
    frames = []
    for source, inference in zip(manifest["frames"], perception["frames"], strict=True):
        fid = source["id"]
        packet = db.execute("SELECT packet FROM journal WHERE id=?", (fid,)).fetchone()
        if packet is None or fid != inference["id"]:
            raise ValueError(f"no matching memory and perception frame for {fid}")
        stored, observations, rgb, _, masks = load_packet(packet[0])
        if any(source[key] != stored[key] for key in ("id", "camera", "rgb_sha256", "time_s")):
            raise ValueError(f"memory contains different camera evidence for {fid}")
        sightings = db.execute(
            "SELECT ordinal,object_id FROM sightings WHERE frame=? ORDER BY ordinal", (fid,)
        ).fetchall()
        overlay = np.zeros((*rgb.shape[:2], 4), dtype=np.uint8)
        boxes = []
        for n, ((ordinal, oid), obs, mask) in enumerate(zip(sightings, observations, masks, strict=True)):
            if ordinal != n:
                raise ValueError(f"missing memory sighting for {fid}")
            boxes.append(dict(id=oid, label=obs["label"], score=obs["score"], bbox=obs["bbox_xyxy"]))
            if mask is not None:
                overlay[mask] = (255, 184, 79, 142) if oid == target_id else (72, 232, 209, 97)
        frames.append(dict(id=fid, camera=source["camera"], t=source["time_s"], boxes=boxes,
                           width=rgb.shape[1], height=rgb.shape[0], rgb=encode_image(Image.fromarray(rgb), "JPEG"),
                           mask=encode_image(Image.fromarray(overlay), "PNG")))
    return frames


def clouds(recording):
    """Place measured LiDAR returns in the memory coordinate system."""
    if not recording:
        return [], [], {}
    path = Path(recording)
    receipt = json.loads(path.read_text())
    tform = np.asarray(receipt["world_from_map"])
    if tform.shape != (4, 4) or not np.all(np.isfinite(tform)):
        raise ValueError("expected a finite world_from_map transform")
    ply = path.parent / "surfaces.ply"
    mapping = json.loads((path.parent / "map.json").read_text())
    with ply.open() as stream:
        for line in stream:
            if line.strip() == "end_header":
                break
        points = np.loadtxt(stream, usecols=(0, 1, 2), ndmin=2)
    # Deterministic decimation affects display density only.
    points = points[::max(1, int(np.ceil(len(points) / 14000)))]
    world = np.einsum("ij,nj->ni", tform[:3, :3], points) + tform[:3, 3]
    path_xyz = []
    for keyframe in mapping["keyframes"]:
        x, y, _ = keyframe["xy_yaw"]
        path_xyz.append((tform @ [x, y, 0, 1])[:3].round(3).tolist())
    return world.round(3).tolist(), path_xyz, receipt


def build_view(out, capture, perception, database, approach, *, target_id, recording=None, replay=None):
    out, capture, perception, database, approach = map(Path, (out, capture, perception, database, approach))
    manifest_bytes = (capture / "frames.json").read_bytes()
    manifest = json.loads(manifest_bytes)
    trial = json.loads((perception / "observations.json").read_text())
    if hashlib.sha256(manifest_bytes).hexdigest() != trial["capture_sha256"]:
        raise ValueError("perception results and camera recording differ")
    with closing(sqlite3.connect(database.resolve().as_uri() + "?mode=ro", uri=True)) as db:
        frames = recorded_frames(db, manifest, trial, target_id)
        db.row_factory = sqlite3.Row
        objects = [dict(row) for row in db.execute(
            "SELECT id,label,x,y,z,state,score,first_seen_s,last_seen_s,r,g,b,uncertainty_m FROM objects ORDER BY id")]
        cells = [tuple(row) for row in db.execute("SELECT x,y,z FROM voxels WHERE occupied=1 ORDER BY x,y,z")]
    target = next((obj for obj in objects if obj["id"] == target_id), None)
    if target is None or not frames:
        raise ValueError("replay requires the recalled memory object and at least one frame")
    report = json.loads((approach / "report.json").read_text())
    reported_target = report.get("recalled_target")
    if reported_target and reported_target["target_id"] != target_id:
        raise ValueError("approach used a different target from the spatial memory query")
    steps = []
    for step in report["steps"]:
        image = media(approach, step["frame"], step.get("frame_sha256"))
        row = dict(action=step["action"], message=step.get("observation", ""), source=step.get("source", report["policy"]),
                   time=step.get("time_s"), image="data:image/jpeg;base64," + base64.b64encode(image).decode("ascii"))
        if step.get("box"):
            with Image.open(io.BytesIO(image)) as original:
                width, height = original.size
            outline = Image.new("RGBA", (width, height))
            box = [round(value * extent / 1000) for value, extent in zip(step["box"], (width, height, width, height), strict=True)]
            ImageDraw.Draw(outline).rectangle(box, outline=(255, 185, 90, 255), width=2)
            row["mask"] = encode_image(outline, "PNG")
        steps.append(row)
    if report.get("final_frame"):
        image = media(approach, report["final_frame"])
        steps.append(dict(action="Final view", source="scorer", message="Go2 front camera after the last command.",
                          image="data:image/jpeg;base64," + base64.b64encode(image).decode("ascii")))
    if not steps:
        raise ValueError("replay requires at least one recorded approach frame")
    lidar, survey, receipt = clouds(recording)
    payload = dict(frames=frames, objects=objects, target=target, steps=steps,
                   passed=report["passed"], physical=report["physical"], checks=report["checks"],
                   cell=CELL_M, voxels=cells, lidar=lidar, survey=survey, receipt=receipt,
                   models=trial["models"], policy=report["policy"])
    files = {"Survey frames": capture / "frames.json", "Perception": perception / "observations.json",
             "Memory database": database, "Approach result": approach / "report.json"}
    handoff = out / "handoff.json"
    if handoff.is_file():
        saved = json.loads(handoff.read_text())
        if saved["target"]["target_id"] != target_id:
            raise ValueError("replay target differs from the controller handoff")
        payload["handoff"] = saved
        files["Controller target"] = handoff
    for label, path in [("Mission video", out / "mission.mp4"), ("Reconstruction preview", out / "recording/preview.jpg"),
                        ("Localization", out / "semantic/localization.json"), ("Memory query", out / "semantic/recall.json")]:
        if path.is_file():
            files[label] = path
    if recording:
        files["Recording receipt"] = Path(recording)
    if replay:
        files["3D approach replay"] = Path(replay)
    payload["files"] = {label: quote(path.resolve(strict=True).relative_to(out.resolve()).as_posix())
                        for label, path in files.items()}
    template = Path(__file__).with_name("memory_demo_view.html").read_text()
    data = json.dumps(payload, separators=(",", ":"), allow_nan=False).replace("<", r"\u003c")
    dest = out / "index.html"
    dest.write_text(template.replace("__MISSION_DATA__", data), encoding="utf-8")
    return dest


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("out", "capture", "perception", "database", "approach"):
        parser.add_argument("--" + name, type=Path, required=True)
    parser.add_argument("--target-id", required=True)
    parser.add_argument("--recording", type=Path)
    parser.add_argument("--replay", type=Path)
    print(build_view(**vars(parser.parse_args())))


if __name__ == "__main__":
    main()
