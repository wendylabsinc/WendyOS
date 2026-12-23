"""Revise robot-camera poses after registering recorded scans with Wendy's planar SLAM."""

import hashlib
import json
import math
import subprocess
import tempfile
from pathlib import Path

import numpy as np

from .perception_geometry import SensorGeometry
from .reconstruct import HERE, level_points, planar_sweep


def planar(x, y, heading):
    c, s = math.cos(heading), math.sin(heading)
    return np.array([[c, -s, 0., x], [s, c, 0., y], [0., 0., 1., 0.], [0., 0., 0., 1.]])


def xy_yaw(pose):
    return [float(pose[0, 3]), float(pose[1, 3]), math.atan2(pose[1, 0], pose[0, 0])]


def _register(sensors):
    """The Go mapper expects odometry at the levelled LiDAR origin in ROS x,y,yaw."""
    raw = {}
    with tempfile.TemporaryFile(mode="w+") as stream:
        for i, t in enumerate(sensors.scan_times):
            base = sensors.base_at(t)
            if base is None:
                continue
            lidar = base @ sensors.base_from_lidar
            x, y, yaw = xy_yaw(lidar)
            tilt = planar(0., 0., -yaw)[:3, :3] @ lidar[:3, :3]
            points = level_points(sensors.ranges[i], sensors.directions, tilt)
            ts = round(float(t) * 1e9)
            if ts in raw:
                raise ValueError("LiDAR timestamps must be distinct in nanoseconds")
            raw[ts] = planar(x, y, yaw)
            stream.write(json.dumps({"time_ns": ts, "odom_xy_yaw": [x, y, yaw],
                                     "ranges_m": planar_sweep(points).tolist()}, allow_nan=False) + "\n")
        if not raw:
            raise ValueError("no LiDAR sweeps with capture-time odometry")
        stream.seek(0)
        proc = subprocess.run(["go", "run", "./mapper"], cwd=HERE, stdin=stream, capture_output=True)
        if proc.returncode:
            raise RuntimeError("Wendy scan registration failed: " + proc.stderr.decode().strip())
    return raw, json.loads(proc.stdout)["keyframes"]


def _registration_deltas(raw, keyframes):
    if not keyframes:
        raise ValueError("scan registration returned no keyframes")
    times = np.array([k["time_ns"] for k in keyframes], dtype=np.int64)
    if np.any(np.diff(times) <= 0) or any(t not in raw for t in times):
        raise ValueError("registration keyframes must match ordered LiDAR exposures")
    solved = np.array([item["xy_yaw"] for item in keyframes], dtype=float)
    if solved.shape != (len(times), 3) or not np.isfinite(solved).all():
        raise ValueError("registration returned an invalid planar pose")
    # The map has an arbitrary origin. Fix only its first keyframe to the
    # measured starting LiDAR pose. No future pose or object landmark enters it.
    world_from_map = raw[times[0]] @ np.linalg.inv(planar(*solved[0]))
    deltas = []
    for ts, estimate in zip(times, solved, strict=True):
        corrected = world_from_map @ planar(*estimate)
        deltas.append(xy_yaw(corrected @ np.linalg.inv(raw[ts])))
    return times, np.asarray(deltas)


def revise_camera_poses(sensors_npz, frames):
    """Return corrected exposure poses and replay metadata, using only recorded sensors.

    Between keyframes the planar map correction varies linearly in translation
    and along the shortest arc in yaw. After the last keyframe its correction
    is held while the capture-time body estimate continues to evolve.
    """
    path = Path(sensors_npz)
    with path.open("rb") as handle:
        digest = hashlib.file_digest(handle, "sha256").hexdigest()
    with np.load(path, allow_pickle=False) as archive:
        if archive["schema"].item() != "wendy.simlab.go2-perception-sensors.v1":
            raise ValueError("expected recorded Go2 perception sensors")
        sensors = SensorGeometry(archive)
    raw, keyframes = _register(sensors)
    times, deltas = _registration_deltas(raw, keyframes)
    at = times.astype(float) / 1e9
    yaw = np.unwrap(deltas[:, 2])
    revised = {}
    missing = []
    for frame in frames:
        if frame["camera"] != "go2_front":
            continue
        fid = frame["id"]
        if fid in revised or fid in missing:
            raise ValueError("duplicate mobile camera frame ID")
        t = frame.get("pose_time_s", frame["time_s"])
        if not math.isfinite(t):
            raise ValueError("invalid exposure time")
        pose = sensors.camera_at("go2_front", t)
        if frame.get("pose_status") == "unavailable" or pose is None:
            missing.append(fid)
            continue
        # np.interp holds the nearest boundary value. The first delta is identity.
        delta = planar(np.interp(t, at, deltas[:, 0]), np.interp(t, at, deltas[:, 1]), np.interp(t, at, yaw))
        revised[fid] = (delta @ pose).tolist()
    metadata = {
        "method": "Wendy planar cslam on levelled Go2 LiDAR", "sensor_sha256": digest,
        "datum": "first registered keyframe aligned to its levelled odometry LiDAR pose in the surveyed start frame",
        "interpolation": "linear world delta xy and unwrapped yaw, held beyond endpoint keyframes",
        "scan_count": len(sensors.scan_times), "scans_with_pose": len(raw), "keyframe_count": len(times),
        "keyframes": [{"time_ns": int(t), "xy_yaw": k["xy_yaw"], "world_delta_xy_yaw": d.tolist()}
                      for t, k, d in zip(times, keyframes, deltas, strict=True)],
        "revised_frames": len(revised), "unavailable_frames": missing,
    }
    return revised, metadata
