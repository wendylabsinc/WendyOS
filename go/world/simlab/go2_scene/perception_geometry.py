"""Capture-time pose interpolation and projection of recorded robot LiDAR returns."""

import math

import numpy as np


def _rigid(matrices):
    matrices = np.asarray(matrices, dtype=float)
    if matrices.ndim < 2 or matrices.shape[-2:] != (4, 4) or not np.isfinite(matrices).all():
        raise ValueError("expected finite 4x4 transforms")
    r = matrices[..., :3, :3]
    if (not np.allclose(matrices[..., 3, :], [0, 0, 0, 1], atol=1e-6)
            or not np.allclose(r.swapaxes(-2, -1) @ r, np.eye(3), atol=1e-5)
            or not np.allclose(np.linalg.det(r), 1, atol=1e-5)):
        raise ValueError("expected rigid transforms with proper rotations")
    return matrices


def _times(values, name):
    values = np.asarray(values, dtype=float)
    if (values.ndim != 1 or not len(values) or not np.isfinite(values).all()
            or np.any(np.diff(values) <= 0)):
        raise ValueError(f"{name} timestamps must be finite and strictly increasing")
    return values


def interpolate_pose(first, last, fraction):
    """Linear translation and shortest-arc rotation between two rigid poses."""
    relative = first[:3, :3].T @ last[:3, :3]
    # A rotation's invariant axis is also the principal eigenvector of its
    # symmetric part, including at pi where the antisymmetric part vanishes.
    _, axes = np.linalg.eigh((relative + relative.T) * 0.5)
    axis = axes[:, -1]
    skew = np.array([relative[2, 1] - relative[1, 2], relative[0, 2] - relative[2, 0],
                     relative[1, 0] - relative[0, 1]])
    angle = math.atan2(np.dot(axis, skew) * 0.5, (np.trace(relative) - 1) * 0.5) * fraction
    x, y, z = axis
    cross = np.array([[0, -z, y], [z, 0, -x], [-y, x, 0]])
    result = np.eye(4)
    result[:3, :3] = first[:3, :3] @ (np.eye(3) + math.sin(angle) * cross + (1-math.cos(angle)) * (cross @ cross))
    result[:3, 3] = first[:3, 3] + fraction * (last[:3, 3] - first[:3, 3])
    return result


class SensorGeometry:
    """Pose and scan estimates. Only sensor archive fields enter the estimated paths."""

    def __init__(self, archive, *, max_pose_gap_s=0.25, max_scan_age_s=0.2, pose_dropout=None):
        if any(not math.isfinite(v) or v <= 0 for v in (max_pose_gap_s, max_scan_age_s)):
            raise ValueError("pose gap and scan age limits must be positive and finite")
        times = _times(archive["pose_time_s"], "pose")
        poses = _rigid(archive["odom_from_base"])
        if poses.shape != (len(times), 4, 4):
            raise ValueError("expected one base transform per pose timestamp")
        if pose_dropout is not None:
            start, end = pose_dropout
            if not (math.isfinite(start) and math.isfinite(end) and start <= end):
                raise ValueError("invalid pose dropout interval")
            keep = (times < start) | (times > end)
            times, poses = times[keep], poses[keep]
        self.times, self.poses = times, poses
        self.max_pose_gap_s = max_pose_gap_s
        self.max_scan_age_s = max_scan_age_s
        self.world_from_odom = _rigid(archive["world_from_odom"])
        self.base_from_camera = _rigid(archive["base_from_camera"])
        self.base_from_lidar = _rigid(archive["base_from_lidar"])
        self.fixed_camera = _rigid(archive["world_from_fixed_camera"])
        if any(p.ndim != 2 for p in (self.world_from_odom, self.base_from_camera, self.base_from_lidar, self.fixed_camera)):
            raise ValueError("expected one rigid calibration matrix per sensor")
        self.scan_times = _times(archive["lidar_time_s"], "LiDAR")
        self.directions = np.asarray(archive["lidar_directions"])
        self.ranges = np.asarray(archive["lidar_ranges_m"])
        if (self.directions.ndim != 2 or self.directions.shape[1] != 3
                or not np.allclose(np.linalg.norm(self.directions, axis=1), 1, atol=1e-5)
                or self.ranges.shape != (len(self.scan_times), len(self.directions))
                or not np.isfinite(self.ranges).all()
                or np.any((self.ranges != 0) & ((self.ranges < 0.1) | (self.ranges > 12.)))):
            raise ValueError("invalid LiDAR ranges or unit directions")

    def base_at(self, t):
        i = self.times.searchsorted(t)
        # Simulation schedules and decimal fault offsets may differ by a few ulps.
        for k in (i, i-1):
            if 0 <= k < len(self.times) and abs(self.times[k] - t) < 1e-9:
                return self.world_from_odom @ self.poses[k]
        if i == 0 or i == len(self.times):
            return None
        gap = self.times[i] - self.times[i-1]
        if gap > self.max_pose_gap_s + 1e-9:
            return None
        pose = interpolate_pose(self.poses[i-1], self.poses[i], (t-self.times[i-1])/gap)
        return self.world_from_odom @ pose

    def camera_at(self, name, t):
        if name == "ip_camera":
            return self.fixed_camera
        if name != "go2_front":
            raise ValueError(f"no calibration for camera {name}")
        base = self.base_at(t)
        return None if base is None else base @ self.base_from_camera

    def lidar_depth(self, t, camera, intrinsics):
        # Each recorded sweep is one instantaneous simulated acquisition. Project
        # from its own base pose to the RGB exposure, including for a fixed camera.
        i = self.scan_times.searchsorted(t + 1e-9, side="right") - 1
        if i < 0 or t - self.scan_times[i] > self.max_scan_age_s + 1e-9:
            return None, {"range_status": "no_fresh_scan"}
        scan_time = float(self.scan_times[i])
        info = {"scan_time_s": scan_time, "scan_age_s": max(0., t-scan_time)}
        scan_pose = self.base_at(scan_time)
        if camera is None or scan_pose is None:
            return None, dict(info, range_status="missing_camera_pose" if camera is None else "missing_lidar_pose")
        hit = self.ranges[i] > 0
        points = self.ranges[i, hit, None] * self.directions[hit]
        camera_from_lidar = np.linalg.solve(camera, scan_pose @ self.base_from_lidar)
        image_points = np.einsum("ij,kj->ki", camera_from_lidar[:3, :3], points) + camera_from_lidar[:3, 3]
        depth = rasterize(image_points, intrinsics)
        return depth, dict(info, range_status="projected", projected_pixels=int(np.count_nonzero(depth)))


def rasterize(points, intrinsics):
    """Sparse optical Z buffer. Only the nearest return survives a pixel collision."""
    h, w = intrinsics["height"], intrinsics["width"]
    fx, fy, cx, cy = (intrinsics[k] for k in ("fx", "fy", "cx", "cy"))
    if min(h, w, fx, fy) <= 0 or not np.isfinite([fx, fy, cx, cy]).all():
        raise ValueError("invalid intrinsics")
    valid = np.isfinite(points).all(axis=1) & (points[:, 2] > 0)
    x, y, z = points[valid].T
    u = x / z * fx + cx
    v = y / z * fy + cy
    inside = (u >= -0.5) & (u < w-0.5) & (v >= -0.5) & (v < h-0.5)
    depth = np.full((h, w), np.inf, dtype=np.float32)
    np.minimum.at(depth, (np.floor(v[inside]+0.5).astype(int), np.floor(u[inside]+0.5).astype(int)), z[inside])
    depth[~np.isfinite(depth)] = 0
    return depth
