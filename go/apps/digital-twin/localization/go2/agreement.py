"""Planar sensor agreement in the room frame, using the existing benchmark tolerances."""
import numpy as np

POSITION_M = .30
HEADING_DEG = 10.


def decode(raw):
    raw = np.asarray(raw, dtype=float)
    if raw.shape[-1] != 4 or not np.isfinite(raw).all() or np.any(np.hypot(raw[..., 2], raw[..., 3]) < 1e-5):
        raise ValueError("The model returned an indeterminate pose")
    return np.concatenate((raw[..., :2], np.arctan2(raw[..., 3:4], raw[..., 2:3])), axis=-1)


def differences(a, b):
    a, b = np.asarray(a, dtype=float), np.asarray(b, dtype=float)
    if a.shape != b.shape or a.shape[-1] != 3 or not (np.isfinite(a).all() and np.isfinite(b).all()):
        raise ValueError("Expected matched finite planar poses")
    position = np.linalg.norm(a[..., :2] - b[..., :2], axis=-1)
    yaw = a[..., 2] - b[..., 2]
    heading = np.abs(np.degrees(np.arctan2(np.sin(yaw), np.cos(yaw))))
    return position, heading


def within(position, heading):
    # Allow for roundoff at an inclusive boundary after radians-to-degrees conversion.
    return (position <= POSITION_M + 1e-12) & (heading <= HEADING_DEG + 1e-12)


def comparison(rgb, lidar):
    position, heading = differences(rgb, lidar)
    return dict(agrees=bool(within(position, heading)), position_delta_m=float(position),
                heading_delta_deg=float(heading))


def evaluate(rgb, lidar, truth):
    agrees = within(*differences(rgb, lidar))
    camera_correct = within(*differences(rgb, truth))
    lidar_correct = within(*differences(lidar, truth))
    return dict(samples=int(agrees.size), agreed=int(agrees.sum()),
                both_correct_when_agreed=int(np.sum(agrees & camera_correct & lidar_correct)),
                one_correct_when_agreed=int(np.sum(agrees & (camera_correct ^ lidar_correct))),
                neither_correct_when_agreed=int(np.sum(agrees & ~camera_correct & ~lidar_correct)))
