"""Reconstruct a MuJoCo map using the same recorded sensors as semantic memory."""

import argparse
import hashlib
import json
import tempfile
import xml.etree.ElementTree as ET
from pathlib import Path

import mujoco
import numpy as np

from .perception_geometry import SensorGeometry
from .perception_localization import planar, xy_yaw
from .reconstruct import reconstruct

SENSOR_SCHEMA = "wendy.simlab.go2-perception-sensors.v1"
CELL_GROUP = np.array([0, 0, 0, 1, 0, 0], dtype=np.uint8)


def digest(path):
    with path.open("rb") as f:
        return hashlib.file_digest(f, "sha256").hexdigest()


def write_survey(sensors, path):
    timestamps, indices, poses, tilt, height = [], [], [], [], []
    for i, t in enumerate(sensors.scan_times):
        base = sensors.base_at(t)
        if base is None:
            continue
        lidar = base @ sensors.base_from_lidar
        x, y, yaw = xy_yaw(lidar)
        timestamps.append(round(float(t) * 1e9))
        indices.append(i)
        poses.append([x, y, yaw])
        height.append(lidar[2, 3])
        tilt.append(planar(0, 0, -yaw)[:3, :3] @ lidar[:3, :3])
    if not indices:
        raise ValueError("no scans have matching recorded odometry")
    np.savez_compressed(path, schema="wendy.simlab.go2-ray-survey.v1", time_ns=timestamps,
                        ranges_m=sensors.ranges[indices], directions=sensors.directions,
                        tilt=tilt, height_m=height, odom=poses)
    return {t: (pose, z) for t, pose, z in zip(timestamps, poses, height, strict=True)}


def surface_mesh(points, path):
    # Four outward faces per measured point. Small disjoint markers preserve gaps
    # in the scan that a triangulated or convex collision surface would close.
    radius = .016
    offsets = radius * np.array([[1, 1, 1], [-1, -1, 1], [-1, 1, -1], [1, -1, -1]])
    indices = [[0, 2, 1], [0, 1, 3], [0, 3, 2], [1, 2, 3]]
    dtype = np.dtype([("normal", "<f4", 3), ("vertices", "<f4", (3, 3)), ("attribute", "<u2")])
    faces = np.zeros((len(points), 4), dtype=dtype)
    faces["vertices"] = points[:, None, None, :] + offsets[indices][None, :, :, :]
    with path.open("wb") as f:
        f.write(b"Wendy recorded lidar returns".ljust(80, b"\x00"))
        f.write(faces.size.to_bytes(4, "little"))
        f.write(faces.tobytes())


def replay_model(directory, grid):
    # The surface PLY uses the first levelled lidar frame, as does the grid.
    with (directory / "surfaces.ply").open() as cloud:
        for line in cloud:
            if line.strip() == "end_header":
                break
        points = np.loadtxt(cloud, ndmin=2)
    surface_mesh(points, directory / "returns.stl")
    root = ET.Element("mujoco", model="Recorded Go2 survey")
    ET.SubElement(root, "compiler", angle="radian")
    asset = ET.SubElement(root, "asset")
    ET.SubElement(asset, "mesh", name="returns", file="returns.stl", maxhullvert="64", inertia="shell")
    world = ET.SubElement(root, "worldbody")
    ET.SubElement(world, "light", pos="0 -3 6", dir="0 .4 -1", directional="true")
    ET.SubElement(world, "geom", type="mesh", mesh="returns", name="measured_returns", group="1",
                  rgba=".64 .78 .73 1", contype="0", conaffinity="0")
    half = grid["cell_size_m"] / 2
    for x, y in grid["occupied_xy"]:
        ET.SubElement(world, "geom", type="box", name=f"cell_{x}_{y}", group="3",
                      pos=f"{(2*x+1)*half:.9g} {(2*y+1)*half:.9g} 0",
                      size=f"{half:.9g} {half:.9g} .055", rgba=".9 .5 .16 .7")
    ET.indent(root)
    ET.ElementTree(root).write(directory / "reconstructed.xml", encoding="utf-8", xml_declaration=True)
    return len(points)


def vertical_hit(model, data, x, y):
    geom = np.array([-1], dtype=np.int32)
    mujoco.mj_ray(model, data, np.array([x, y, 1.]), np.array([0., 0., -1.]), CELL_GROUP, True, -1, geom)
    return model.geom(int(geom[0])).name if geom[0] >= 0 else None


def load_replay(directory):
    model = mujoco.MjModel.from_xml_path(str(directory / "reconstructed.xml"))
    data = mujoco.MjData(model)
    mujoco.mj_forward(model, data)
    return model, data


def render_preview(model, data, directory, grid):
    from PIL import Image

    cells = np.array(grid["occupied_xy"]) * grid["cell_size_m"]
    lo, hi = cells.min(axis=0), cells.max(axis=0)
    camera = mujoco.MjvCamera()
    camera.lookat[:] = [*(.5 * (lo + hi)), .3]
    camera.distance = max(1.5, 1.4 * (hi - lo).max())
    camera.azimuth, camera.elevation = 132, -44
    options = mujoco.MjvOption()
    options.geomgroup[3] = 1
    with mujoco.Renderer(model, height=400, width=640) as renderer:
        renderer.update_scene(data, camera=camera, scene_option=options)
        Image.fromarray(renderer.render()).save(directory / "preview.jpg", quality=90)


def check_replay(directory, grid):
    model, data = load_replay(directory)
    size = grid["cell_size_m"]
    # Raycast every occupied cell and a deterministic spread of free cells.
    free = sorted(grid["free_xy"])[::max(1, len(grid["free_xy"]) // 128)]
    if not grid["occupied_xy"] or not free:
        raise ValueError("recording must establish occupied and free map cells")
    for occupied, cells in ((True, grid["occupied_xy"]), (False, free)):
        for x, y in cells:
            name = vertical_hit(model, data, (x+.5)*size, (y+.5)*size)
            expected = f"cell_{x}_{y}" if occupied else None
            if name != expected:
                raise ValueError(f"MuJoCo ray at captured cell {(x,y)} hit {name}, expected {expected}")
    render_preview(model, data, directory, grid)
    return len(grid["occupied_xy"]) + len(free)


def replay_recording(capture_dir, out):
    capture_dir, out = Path(capture_dir), Path(out)
    if out.exists():
        raise FileExistsError(f"choose a new output directory: {out}")
    manifest = capture_dir / "frames.json"
    capture = json.loads(manifest.read_text())
    source = capture_dir / "sensors.npz"
    sensor_hash = digest(source)
    if (capture.get("sensors_schema") != SENSOR_SCHEMA or capture.get("sensors") != source.name
            or sensor_hash != capture.get("sensors_sha256")):
        raise ValueError("sensor recording differs from the capture manifest")
    out.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(dir=out.parent, prefix=".recording-") as temporary:
        work = Path(temporary)
        bundle = work / "map"
        survey = work / "survey.npz"
        with np.load(source, allow_pickle=False) as archive:
            if archive["schema"].item() != SENSOR_SCHEMA:
                raise ValueError("expected recorded Go2 perception sensors")
            sensors = SensorGeometry(archive)
        joined = write_survey(sensors, survey)
        grid = reconstruct(survey, bundle)
        survey.rename(bundle / survey.name)
        first = grid["keyframes"][0]
        pose, z = joined[first["time_ns"]]
        world_from_map = planar(*pose) @ np.linalg.inv(planar(*first["xy_yaw"]))
        world_from_map[2, 3] = z
        count = replay_model(bundle, grid)
        verified = check_replay(bundle, grid)
        receipt = {
            "origin": "MuJoCo simulation", "clock": capture["clock"], "engine": f"MuJoCo {mujoco.__version__}",
            "capture_sha256": digest(manifest), "sensor_sha256": sensor_hash,
            "camera_frames": len(capture["frames"]), "camera_ids": sorted({f["camera"] for f in capture["frames"]}),
            "lidar_scans": len(sensors.scan_times), "scans_with_odometry": len(joined),
            "odom_samples": len(sensors.times), "duration_s": float(sensors.times[-1] - sensors.times[0]),
            "keyframes": len(grid["keyframes"]), "occupied_cells": len(grid["occupied_xy"]),
            "free_cells": len(grid["free_xy"]), "surface_points": count, "world_from_map": world_from_map.tolist(),
            "map_sha256": digest(bundle / "map.json"), "survey_sha256": grid["recording_sha256"],
            "replay_sha256": digest(bundle / "reconstructed.xml"), "surface_mesh_sha256": digest(bundle / "returns.stl"),
            "replay_verified": True, "cell_rays_verified": verified,
            "collision_geometry": "Occupied cells within 5.5 cm above or below the first levelled lidar plane.",
        }
        (bundle / "receipt.json").write_text(json.dumps(receipt, indent=2, allow_nan=False) + "\n")
        bundle.rename(out)
    return receipt


def lookup_world_xy(directory, x, y):
    """Inspect the reconstructed scan plane at a room-frame point from memory."""
    directory = Path(directory)
    receipt = json.loads((directory / "receipt.json").read_text())
    grid = json.loads((directory / "map.json").read_text())
    if (digest(directory / "map.json") != receipt["map_sha256"]
            or digest(directory / "reconstructed.xml") != receipt["replay_sha256"]
            or digest(directory / "returns.stl") != receipt["surface_mesh_sha256"]):
        raise ValueError("map or replay changed since the recording was verified")
    if not np.isfinite([x, y]).all():
        raise ValueError("expected finite room coordinates")
    world = np.asarray(receipt["world_from_map"])
    local = (np.linalg.inv(world) @ [x, y, world[2, 3], 1])[:2]
    size = grid["cell_size_m"]
    cell = np.floor(local / size).astype(int).tolist()
    state = "occupied" if cell in grid["occupied_xy"] else "free" if cell in grid["free_xy"] else "unknown"
    occupied = np.array(grid["occupied_xy"])
    # Distance to cell surfaces, including zero inside a measured obstacle.
    distance = np.maximum(np.abs(local - (occupied+.5)*size) - size/2, 0)
    model, data = load_replay(directory)
    hit = vertical_hit(model, data, *local)
    return dict(world_xy_m=[float(x), float(y)], cell_xy=cell, state=state, cell_size_m=size,
                nearest_occupied_m=float(np.min(np.linalg.norm(distance, axis=1))),
                replay_geom=hit, matches_replay=(hit is not None) == (state == "occupied"))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--capture", type=Path, required=True)
    parser.add_argument("--out", type=Path, required=True)
    args = parser.parse_args()
    print(json.dumps(replay_recording(args.capture, args.out), indent=2))


if __name__ == "__main__":
    main()
