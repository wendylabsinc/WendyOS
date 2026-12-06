"""Check a survey against MuJoCo rays from independent positions in the test room."""

import argparse
import hashlib
import itertools
import json
from collections import defaultdict
from pathlib import Path

import mujoco
import numpy as np


def read_surface(path):
    with path.open() as f:
        for line in f:
            if line.strip() == "end_header":
                break
        return np.loadtxt(f, ndmin=2)


def structure_distances(model, data, cloud):
    """Distance from mapped non-floor points to the nearest test room surface."""
    points = cloud[cloud[:, 2] >= 0.15]
    if not len(points):
        raise ValueError("map contains no structure above the floor")
    nearest = np.full(len(points), np.inf)
    for i in np.flatnonzero(model.geom_group == 0):
        local = np.einsum(
            "ni,ij->nj", points - data.geom_xpos[i], data.geom_xmat[i].reshape(3, 3)
        )
        size, kind = model.geom_size[i], model.geom_type[i]
        if kind == mujoco.mjtGeom.mjGEOM_BOX:
            d = np.abs(local) - size
        elif kind == mujoco.mjtGeom.mjGEOM_CYLINDER:
            d = np.column_stack(
                (
                    np.linalg.norm(local[:, :2], axis=1) - size[0],
                    np.abs(local[:, 2]) - size[1],
                )
            )
        elif kind == mujoco.mjtGeom.mjGEOM_SPHERE:
            d = (np.linalg.norm(local, axis=1) - size[0])[:, None]
        else:
            raise ValueError(f"unsupported reference geometry: {model.geom(i).name}")
        # Inside each solid use distance to the nearest face. Outside use
        # Euclidean distance, including at edges and corners.
        distance = np.linalg.norm(np.maximum(d, 0), axis=1) + np.minimum(
            d.max(axis=1), 0
        )
        np.minimum(nearest, np.abs(distance), out=nearest)
    return nearest


def verify(scene, truth_file, recording, output):
    model = mujoco.MjModel.from_xml_path(str(scene))
    data = mujoco.MjData(model)
    mujoco.mj_forward(model, data)
    with np.load(truth_file) as truth, np.load(recording) as sensors:
        if (
            sensors["scene_sha256"].item()
            != hashlib.sha256(scene.read_bytes()).hexdigest()
        ):
            raise ValueError("recording belongs to a different scene")
        times = truth["time_ns"]
        poses = truth["xy_yaw"]
        heights = truth["height_m"]
        if not np.array_equal(times, sensors["time_ns"]):
            raise ValueError("truth and survey capture times differ")
        odom = sensors["odom"]
    result = json.loads((output / "map.json").read_text())
    with recording.open("rb") as f:
        if result["recording_sha256"] != hashlib.file_digest(f, "sha256").hexdigest():
            raise ValueError("map belongs to a different recording")
    frames = result["keyframes"]
    indices = np.searchsorted(times, [f["time_ns"] for f in frames])
    if np.any(indices >= len(times)) or not np.array_equal(
        times[indices], [f["time_ns"] for f in frames]
    ):
        raise ValueError("map keyframe is missing from recording")
    start = indices[0]
    # Fix alignment at the first capture. Fitting a transform to the full
    # trajectory would hide errors in scale, heading, or the lidar mount.
    x, y, yaw = poses[start]
    c, s = np.cos(yaw), np.sin(yaw)
    xy = poses[indices, :2] - [x, y]
    actual = np.column_stack(
        (c * xy[:, 0] + s * xy[:, 1], -s * xy[:, 0] + c * xy[:, 1])
    )
    estimate = np.array([f["xy_yaw"] for f in frames])
    dx, dy = (odom[indices, :2] - odom[start, :2]).T
    co, so = np.cos(odom[start, 2]), np.sin(odom[start, 2])
    dead_reckoning = np.column_stack((co * dx + so * dy, -so * dx + co * dy))

    def rmse(predicted):
        return float(np.mean(np.sum((actual - predicted) ** 2, axis=1)) ** 0.5)

    cloud = read_surface(output / "surfaces.ply")
    # Put the measured surfaces back into the independently known scene frame.
    wx = x + c * cloud[:, 0] - s * cloud[:, 1]
    wy = y + s * cloud[:, 0] + c * cloud[:, 1]
    cloud = np.column_stack((wx, wy, heights[start] + cloud[:, 2]))
    tolerance = 0.08
    buckets = defaultdict(list)
    for key, point in zip(np.floor(cloud / tolerance).astype(int), cloud):
        buckets[tuple(key)].append(point)
    buckets = {key: np.array(points) for key, points in buckets.items()}
    neighbours = list(itertools.product((-1, 0, 1), repeat=3))
    groups = np.array([1, 0, 0, 0, 0, 0], dtype=np.uint8)
    geom_id = np.empty(1, dtype=np.int32)
    errors = []
    for origin in ((-0.35, -0.7, 0.45), (1.55, 0.86, 0.52), (3.15, -0.55, 0.43)):
        for elevation in np.radians((-6, 0, 8, 17)):
            for bearing in np.linspace(-np.pi, np.pi, 72, endpoint=False):
                direction = np.array(
                    [
                        np.cos(elevation) * np.cos(bearing),
                        np.cos(elevation) * np.sin(bearing),
                        np.sin(elevation),
                    ]
                )
                distance = mujoco.mj_ray(
                    model, data, origin, direction, groups, True, -1, geom_id
                )
                point = origin + distance * direction
                if not 0.1 <= distance <= 12 or point[2] < 0.15:
                    continue  # Ground cannot dominate the score.
                cell = np.floor(point / tolerance).astype(int)
                nearest = np.inf
                for delta in neighbours:
                    block = buckets.get(tuple(cell + delta))
                    if block is not None:
                        nearest = min(
                            nearest, np.linalg.norm(block - point, axis=1).min()
                        )
                errors.append(nearest)
    if not errors:
        raise ValueError("no held-out structure returns in test room")
    errors = np.asarray(errors)
    metrics = {
        "keyframes": len(frames),
        "surface_voxels": len(cloud),
        "path_m": float(np.linalg.norm(np.diff(poses[:, :2], axis=0), axis=1).sum()),
        "odometry_rmse_m": rmse(dead_reckoning),
        "mapped_rmse_m": rmse(estimate[:, :2]),
        "heldout_structure_returns": len(errors),
        "heldout_within_8cm": float(np.mean(errors <= tolerance)),
        "mapped_structure_p95_error_m": float(
            np.quantile(structure_distances(model, data, cloud), 0.95)
        ),
    }
    if mujoco.mj_name2id(model, mujoco.mjtObj.mjOBJ_GEOM, "door_lintel") >= 0:
        # Measure the two observed jambs at robot height, independently of
        # the authored width. The scene only tells us which cross-section to inspect.
        lintel = model.geom("door_lintel")
        centre = data.geom_xpos[lintel.id]
        wall = cloud[
            (np.abs(cloud[:, 0] - centre[0]) < 0.09)
            & (cloud[:, 2] > 0.22)
            & (cloud[:, 2] < 0.65)
        ]
        south, north = wall[wall[:, 1] < centre[1], 1], wall[wall[:, 1] >= centre[1], 1]
        if not len(south) or not len(north):
            raise ValueError("survey missed a jamb")
        metrics["measured_door_width_m"] = float(
            np.quantile(north, 0.005) - np.quantile(south, 0.995)
        )
        metrics["scene_door_width_m"] = float(2 * lintel.size[1])
        # The route starts on the near side and crosses twice.
        side = poses[:, 0] > centre[0]
        metrics["lidar_door_crossings"] = int(np.count_nonzero(side[1:] != side[:-1]))
    return metrics


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--scene", type=Path, required=True)
    parser.add_argument(
        "--recording", type=Path, required=True, help="recording directory"
    )
    parser.add_argument("--map", type=Path, required=True)
    args = parser.parse_args()
    print(
        json.dumps(
            verify(
                args.scene,
                args.recording / "truth.npz",
                args.recording / "survey.npz",
                args.map,
            ),
            indent=2,
        )
    )
