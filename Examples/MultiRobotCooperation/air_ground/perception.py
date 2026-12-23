"""Constrained RGB-D beacon detection, independent of the simulator.

Appearance contract: a red 0.30 x 0.30 x 0.50 m upright box with a matte white
0.12 m square at the centre of its top and each side. Marker faces lie 1 mm
outside the box. This is a geometric/color detector, not learned recognition.
Its quality score is a heuristic; covariance is propagated from supplied pose
uncertainty and stated sensor floors, not an empirically calibrated guarantee.
No model, object IDs, world geometry or true robot pose enter this module.
"""

from __future__ import annotations

import copy
from dataclasses import dataclass
import math

import numpy as np

MARKER_SIDE_M = .12
POSE_COVARIANCE_ORDER = "x,y,z,rx,ry,rz; metres/radians; perturbations in world ENU axes"


def _transform(value, name):
    matrix = np.asarray(value, dtype=np.float64)
    if (matrix.shape != (4, 4) or not np.isfinite(matrix).all()
            or not np.allclose(matrix[3], [0, 0, 0, 1], atol=1e-8)
            or not np.allclose(matrix[:3, :3].T @ matrix[:3, :3], np.eye(3), atol=1e-5)
            or not np.isclose(np.linalg.det(matrix[:3, :3]), 1, atol=1e-5)):
        raise ValueError(f"{name} must be a finite rigid 4x4 transform")
    return matrix


def validate_calibration(calibration):
    width, height = calibration["width"], calibration["height"]
    if type(width) is not int or type(height) is not int or not 16 <= width <= 640 or not 16 <= height <= 480:
        raise ValueError("unsupported camera dimensions")
    intrinsics = np.asarray(calibration["intrinsics_fx_fy_cx_cy"], dtype=np.float64)
    if (intrinsics.shape != (4,) or not np.isfinite(intrinsics).all()
            or np.any(intrinsics[:2] <= 0) or not 0 <= intrinsics[2] < width or not 0 <= intrinsics[3] < height):
        raise ValueError("invalid camera intrinsics")
    if calibration.get("depth_convention") != "optical_z_metres":
        raise ValueError("depth must be optical-axis Z in metres")
    if np.any(np.asarray(calibration.get("distortion", [0]*5), dtype=float) != 0):
        raise ValueError("detector requires rectified camera pixels")
    _transform(calibration["body_from_optical"], "body_from_optical")
    return width, height, intrinsics


def _stamp(stamp):
    for key in ("epoch", "simulation_ns", "host_unix_ns"):
        if type(stamp.get(key)) is not int or stamp[key] < 0:
            raise ValueError(f"{key} must be a nonnegative original acquisition timestamp/counter")
    if not isinstance(stamp.get("capture_id"), str) or not stamp["capture_id"]:
        raise ValueError("capture_id is required")


@dataclass(frozen=True)
class RGBDFrame:
    rgb: np.ndarray
    depth_m: np.ndarray
    calibration: dict
    stamp: dict

    def __post_init__(self):
        width, height, _ = validate_calibration(self.calibration)
        _stamp(self.stamp)
        if self.rgb.dtype != np.uint8 or self.rgb.shape != (height, width, 3):
            raise ValueError("RGB must match calibration and have uint8 channels")
        if self.depth_m.shape != (height, width) or not np.issubdtype(self.depth_m.dtype, np.floating):
            raise ValueError("depth must be a floating point array matching calibration")
        for key in ("rgb", "depth_m"):
            array = np.array(getattr(self, key), copy=True)
            array.flags.writeable = False
            object.__setattr__(self, key, array)
        object.__setattr__(self, "calibration", copy.deepcopy(self.calibration))
        object.__setattr__(self, "stamp", copy.deepcopy(self.stamp))


def estimated_camera_pose(position, quaternion_wxyz, calibration):
    """Compose estimated world_from_body with a calibrated static extrinsic."""
    position = np.asarray(position, dtype=float)
    q = np.asarray(quaternion_wxyz, dtype=float)
    if position.shape != (3,) or not np.isfinite(position).all() or q.shape != (4,) or not np.isfinite(q).all() or not np.isclose(np.linalg.norm(q), 1, atol=1e-3):
        raise ValueError("estimated body pose requires finite position and unit wxyz quaternion")
    w, x, y, z = q / np.linalg.norm(q)
    transform = np.eye(4)
    transform[:3, :3] = [[1-2*(y*y+z*z), 2*(x*y-z*w), 2*(x*z+y*w)],
                          [2*(x*y+z*w), 1-2*(x*x+z*z), 2*(y*z-x*w)],
                          [2*(x*z-y*w), 2*(y*z+x*w), 1-2*(x*x+y*y)]]
    transform[:3, 3] = position
    return transform @ _transform(calibration["body_from_optical"], "body_from_optical")


def camera_pose_covariance(body_covariance, world_from_body_rotation, calibration):
    """Shift world-axis body pose covariance to the optical camera origin."""
    covariance = _covariance(body_covariance)
    rotation = np.asarray(world_from_body_rotation, dtype=float)
    if rotation.shape != (3, 3) or not np.allclose(rotation.T @ rotation, np.eye(3), atol=1e-5):
        raise ValueError("world_from_body_rotation must be orthonormal")
    lever = rotation @ np.asarray(calibration["body_from_optical"], dtype=float)[:3, 3]
    jacobian = np.eye(6)
    jacobian[:3, 3:] = -_skew(lever)
    return jacobian @ covariance @ jacobian.T


def _covariance(value):
    covariance = np.asarray(value, dtype=np.float64)
    if (covariance.shape != (6, 6) or not np.isfinite(covariance).all()
            or not np.allclose(covariance, covariance.T, atol=1e-9)
            or np.linalg.eigvalsh(covariance).min() < -1e-10):
        raise ValueError("pose covariance must be finite symmetric positive-semidefinite 6x6")
    return covariance


def _skew(v):
    x, y, z = v
    return np.array([[0, -z, y], [z, 0, -x], [-y, x, 0]])


def _components(mask):
    """Bounded 4-connected components without an optional vision dependency."""
    height, width = mask.shape
    pending = mask.copy()
    for flat in np.flatnonzero(mask):
        y, x = divmod(int(flat), width)
        if not pending[y, x]:
            continue
        pending[y, x] = False
        stack, points = [(y, x)], []
        while stack:
            row, col = stack.pop()
            points.append((row, col))
            for yy, xx in ((row-1, col), (row+1, col), (row, col-1), (row, col+1)):
                if 0 <= yy < height and 0 <= xx < width and pending[yy, xx]:
                    pending[yy, xx] = False
                    stack.append((yy, xx))
        yield np.asarray(points, dtype=np.int32)


def _dilate(mask):
    padded = np.pad(mask, 1)
    return np.logical_or.reduce([padded[y:y+mask.shape[0], x:x+mask.shape[1]] for y in range(3) for x in range(3)])


def detect_beacon(frame: RGBDFrame, world_from_optical, pose_covariance, *,
                  pose_stamp=None, max_time_skew_ns=50_000_000):
    """Estimate beacon centre from pixels/depth and an externally estimated pose.

    Covariance order is x,y,z,rx,ry,rz, with world-axis metre/radian errors at the
    optical origin. Supply pose_stamp={epoch,simulation_ns}; mismatched clocks
    reject the frame. An omitted pose_stamp means the caller explicitly aligned
    its estimate to frame.stamp. No acquisition times are replaced at delivery.
    """
    transform = _transform(world_from_optical, "estimated_world_from_optical")
    pose_covariance = _covariance(pose_covariance)
    _, _, (fx, fy, cx, cy) = validate_calibration(frame.calibration)
    stamp = copy.deepcopy(frame.stamp)
    base = {"accepted": False, "quality_score": 0., "stamp": stamp,
            "confidence_interpretation": "heuristic marker quality; not calibrated success probability"}
    if pose_stamp is not None and (pose_stamp.get("epoch") != stamp["epoch"]
            or type(pose_stamp.get("simulation_ns")) is not int
            or abs(pose_stamp["simulation_ns"]-stamp["simulation_ns"]) > max_time_skew_ns):
        return {**base, "reason": "pose_capture_time_mismatch"}
    rgb = frame.rgb.astype(np.float32)
    # Shaded vertical faces are much darker than the top. Chromatic ratios
    # identify red; a modest intensity floor only rejects near-black pixels.
    red = (rgb[..., 0] > 25) & (rgb[..., 0] > 1.6*rgb[..., 1]) & (rgb[..., 0] > 1.5*rgb[..., 2])
    maximum, minimum = rgb.max(axis=2), rgb.min(axis=2)
    white = (minimum > 35) & ((maximum-minimum) < .18*maximum)
    candidates = []
    for red_pixels in _components(red):
        if len(red_pixels) < 20:
            continue
        lo, hi = red_pixels.min(axis=0), red_pixels.max(axis=0)+1
        if np.any(hi-lo < 5):
            continue
        local_white = white[lo[0]:hi[0], lo[1]:hi[1]]
        local_red = red[lo[0]:hi[0], lo[1]:hi[1]]
        for pixels in _components(local_white):
            if len(pixels) < 18:
                continue
            low, high = pixels.min(axis=0), pixels.max(axis=0)
            if np.any(low < 1) or np.any(high >= np.array(local_white.shape)-1) or np.any(high-low < 2):
                continue
            mask = np.zeros_like(local_white)
            mask[pixels[:, 0], pixels[:, 1]] = True
            # Skip the immediate antialiased white/red transition. This ring
            # still tests the surrounding appearance, not an object ID mask.
            inner = _dilate(mask)
            surround = _dilate(inner) & ~inner
            red_surround = float(local_red[surround].mean())
            if red_surround < .7:
                continue
            yy, xx = (pixels + lo).T
            depth = frame.depth_m[yy, xx]
            valid = np.isfinite(depth) & (depth > .08) & (depth < 4.)
            if valid.mean() < .9:
                continue
            yy, xx, depth = yy[valid], xx[valid], depth[valid]
            points = np.column_stack(((xx-cx)*depth/fx, (yy-cy)*depth/fy, depth))
            centre = points.mean(axis=0)
            _, singular, axes = np.linalg.svd(points-centre, full_matrices=False)
            dimensions = np.sqrt(12)*singular[:2]/math.sqrt(len(points))
            residual = float(singular[-1]/math.sqrt(len(points)))
            if np.any(dimensions < .075) or np.any(dimensions > .165) or residual > .008:
                continue
            normal = axes[-1]
            if normal @ centre > 0:
                normal = -normal
            world_normal = transform[:3, :3] @ normal
            if world_normal[2] > .8:
                inset = .251
            elif abs(world_normal[2]) < .3:
                inset = .151
            else:
                continue
            # The known marker is centred on a face; move inward along its
            # observed surface normal to recover the box's centre.
            local_target = centre-normal*inset
            world_target = transform[:3, :3] @ local_target + transform[:3, 3]
            ray = transform[:3, :3] @ local_target
            jacobian = np.column_stack((np.eye(3), -_skew(ray)))
            pixel_sigma = .5*float(np.median(depth))/min(fx, fy)
            sigma = math.sqrt(.012**2 + pixel_sigma**2 + residual**2)
            covariance = jacobian @ pose_covariance @ jacobian.T + np.eye(3)*sigma*sigma
            quality = min(red_surround, 1-residual/.012, min(1., len(points)/40),
                          math.exp(-float(np.max(np.abs(dimensions-MARKER_SIDE_M)))/.08))
            candidates.append({"target": world_target, "covariance": covariance,
                "quality": quality, "range_m": float(np.linalg.norm(centre)),
                "pixels": len(points), "bbox": [int(xx.min()), int(yy.min()), int(xx.max()+1), int(yy.max()+1)],
                "marker_dimensions_m": dimensions.tolist(), "plane_residual_m": residual})
    if not candidates:
        return {**base, "reason": "insufficient_marker_evidence"}
    selected = max(candidates, key=lambda item: item["quality"])
    if any(np.linalg.norm(item["target"]-selected["target"]) > .15 for item in candidates):
        return {**base, "reason": "ambiguous_multiple_markers", "candidate_count": len(candidates)}
    covariance = selected["covariance"][:2, :2]
    sigma_max = float(np.sqrt(np.linalg.eigvalsh(covariance).max()))
    if selected["quality"] < .45 or sigma_max > .20:
        return {**base, "reason": "insufficient_pose_or_marker_quality", "sigma_max_m": sigma_max}
    point = selected["target"]
    return {**base, "accepted": True, "reason": "marked_beacon_detected",
        "target": {"x": float(point[0]), "y": float(point[1])},
        "target_xyz": point.tolist(), "covariance_xy": covariance.tolist(),
        "sigma_max_m": sigma_max, "quality_score": round(selected["quality"], 4),
        "observation": {**stamp, "range_m": selected["range_m"],
            "origin": transform[:3, 3].tolist(), "sensor": "rendered RGB-D red-border/white-square detector with estimated camera pose",
            "bbox_xyxy": selected["bbox"], "marker_pixels": selected["pixels"],
            "marker_dimensions_m": selected["marker_dimensions_m"],
            "plane_residual_m": selected["plane_residual_m"],
            "pose_covariance_order": POSE_COVARIANCE_ORDER,
            "quality_score": round(selected["quality"], 4), "covariance_xy": covariance.tolist()}}
