"""Passive mapping replay from MuJoCo sensors, with live Wendy Data commits.

Scripted sensor exposures represent ordinary-task viewpoints. No robot commands
are issued. Absolute pose and scene identity are used by the sensor generator,
never supplied to room recognition or map maintenance.
"""
import argparse
import base64
import io
import hashlib
import importlib.metadata
import json
from pathlib import Path
import sys
import time

import numpy as np
from PIL import Image

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from g1_sim.background_mapping import BackgroundMapper
from g1_sim.mapping_recording import LiveRecorder
from scorer_scene import SceneWorld, DESK_DIRECTION


def compare_tabletop(before, after, world, local_origin):
    """Evaluator-only truth regions. These values never enter the mapper."""
    old = {tuple(p) for p in before["furniture"]}
    new = {tuple(p) for p in after["furniture"]}
    c, s = np.cos(local_origin[2]), np.sin(local_origin[2])
    rotation = np.array([[c, -s], [s, c]])

    def region(points, moved):
        result = set()
        for point in points:
            xy = rotation @ np.array(point[:2])+local_origin[:2]
            original = world.desk_rotation.T @ (xy-world.desk_center)
            shifted = world.desk_rotation.T @ (xy-world.desk_center-.3*DESK_DIRECTION)
            inside = np.all(np.abs(shifted if moved else original) <= world.desk_half_size+.05)
            outside = np.any(np.abs(original if moved else shifted) > world.desk_half_size+.05)
            if .65 <= point[2] <= .85 and inside and outside:
                result.add(point)
        return result

    old_only = region(old, False)
    return dict(old_only_cells_before=len(old_only), old_only_cells_removed=len(old_only-new),
                old_only_cells_remaining=len(old_only & new),
                new_only_cells_added=len(region(new-old, True)),
                all_furniture_cells_added=len(new-old), all_furniture_cells_removed=len(old-new),
                region_note="Evaluator uses true tabletop footprints only after mapping, with 5 cm voxel tolerance.")


def observation(capture, pose, epoch, stamp):
    local = capture["calibration"]["body_from_lidar"]
    origin = np.array(local["position_m"])
    rotation = np.array(local["rotation_row_major"]).reshape(3, 3)
    yaw = .37*epoch
    c, s = np.cos(yaw), np.sin(yaw)
    xy = np.array([[c, -s], [s, c]]) @ pose[:2] + [4.*epoch, -3.*epoch]
    image = io.BytesIO()
    Image.fromarray(capture["rgb"]).save(image, format="JPEG", quality=80)
    return dict(points_body=capture["full_xyz"] @ rotation.T+origin,
        origin_body=origin, body_height_m=1., odometry=np.array([*xy, pose[2]+yaw]),
        odometry_uncertainty_m=.02, epoch=epoch, simulation_ns=stamp,
        acquisition_host=capture["host_clock"], calibration=capture["calibration"],
        camera={"encoding": "jpeg", "width": 160, "height": 90,
                "data_base64": base64.b64encode(image.getvalue()).decode()},
        source="simulated sensors with a different odometry origin on every visit")


def run(args):
    output = Path(args.output)
    output.mkdir(parents=True, exist_ok=False)
    source_root = Path(__file__).resolve().parents[1]
    source_files = list((source_root/"g1_sim").glob("*.py"))+[Path(__file__), source_root/"tools/scorer_scene.py"]
    (output/"source-sha256.json").write_text(json.dumps({str(p.relative_to(source_root)):
        hashlib.sha256(p.read_bytes()).hexdigest() for p in source_files}, indent=2)+"\n")
    recorder = LiveRecorder(args.recorder, spool_dir=output/"outbox", store=output/"wendy-data",
                            export=output/"mapping.wdr", max_pending_records=512, max_pending_bytes=64*1024**2)
    mapper = BackgroundMapper(output/"mapper", recorder)
    world = SceneWorld("room_b")
    poses = [np.array([x, y, .15]) for y in (-2.4, -1.6, -.8, 0., .8, 1.6, 2.4)
             for x in (-2.4, -1.6, -.8, 0., .8, 1.6, 2.4) if world.valid_pose((x, y))][:args.poses]
    phases, rows, snapshots_by_phase = [], [], {}
    started = time.perf_counter()
    try:
        for epoch, (phase, scenario) in enumerate((("unknown_room", "baseline"),
                ("recognized_revisit", "baseline"), ("desk_moved_30cm", "desk_30cm"))):
            phase_rows = []
            for i, pose in enumerate(poses):
                stamp = (i+1)*1_000_000_000
                capture = world.capture(pose, scenario=scenario, simulation_ns=stamp)
                state = mapper.process(observation(capture, pose, epoch, stamp))
                update = state.get("last_update", {})
                row = dict(phase=phase, index=i, state=state["state"], room_id=state.get("room_id"),
                           occupied=update.get("occupied", 0), removed=update.get("removed", 0),
                           residual=state.get("localization", {}).get("residual"))
                rows.append(row)
                phase_rows.append(row)
                if (i+1) % 8 == 0:
                    print(json.dumps(dict(stage=phase, samples=i+1, state=row["state"], room_id=row["room_id"])), flush=True)
            snapshots = {room: mapper.store.snapshot(room) for room in mapper.store.list_rooms()}
            snapshots_by_phase[phase] = snapshots
            (output/f"{phase}-maps.json").write_text(json.dumps(snapshots, indent=2)+"\n")
            phases.append(dict(phase=phase, samples=len(phase_rows),
                states={key: sum(r["state"] == key for r in phase_rows) for key in sorted({r["state"] for r in phase_rows})},
                occupied=sum(r["occupied"] for r in phase_rows), removed=sum(r["removed"] for r in phase_rows),
                rooms={key: {"state": value["state"], "structure_cells": len(value["structure"]),
                             "furniture_cells": len(value["furniture"])} for key, value in snapshots.items()}))
        flushed = recorder.flush(timeout=30.)
        known_room = next(room for room, data in snapshots_by_phase["unknown_room"].items() if data["state"] == "accepted")
        control = compare_tabletop(snapshots_by_phase["unknown_room"][known_room],
                                  snapshots_by_phase["recognized_revisit"][known_room], world, poses[0])
        changed = compare_tabletop(snapshots_by_phase["recognized_revisit"][known_room],
                                  snapshots_by_phase["desk_moved_30cm"][known_room], world, poses[0])
        result = dict(schema="wendy.background-map-demo.v1", phases=phases, observations=rows,
            package_versions={name: importlib.metadata.version(name) for name in ("numpy", "mujoco", "Pillow", "protobuf")},
            recorder_sha256=hashlib.sha256(Path(args.recorder).read_bytes()).hexdigest(),
            recording_visible_before_close=recorder.status, live_flush_succeeded=flushed,
            tabletop_evaluation={"unchanged_control": control, "desk_moved_30cm": changed},
            seconds=time.perf_counter()-started,
            limitations=["Planar sensor exposures, not locomotion or physical readiness.",
                         "Voxel furniture geometry, not semantic table identities or a CAD mesh rewrite.",
                         "Synthetic odometry and instantaneous camera/LiDAR exposures."])
        (output/"report.json").write_text(json.dumps(result, indent=2)+"\n")
        print(json.dumps({"phases": phases, "tabletop": result["tabletop_evaluation"],
                          "recording": recorder.status, "seconds": result["seconds"]}, indent=2), flush=True)
    finally:
        closed = mapper.close()
        world.close()
        if "result" in locals():
            result["recording_after_close"] = closed
            if (output/"mapping.wdr").exists():
                result["export_sha256"] = hashlib.sha256((output/"mapping.wdr").read_bytes()).hexdigest()
            (output/"report.json").write_text(json.dumps(result, indent=2)+"\n")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--output", required=True)
    parser.add_argument("--recorder", required=True)
    parser.add_argument("--poses", type=int, default=32)
    run(parser.parse_args())
