"""Image perturbations and room-tile assignments shared by pose training and calibration."""

import math

import numpy as np
from PIL import Image


def rolled_view(image, transform, degrees, zoom):
    # A counter-clockwise image rotation is a positive roll about camera +Z.
    angle = math.radians(degrees)
    c, s = math.cos(angle), math.sin(angle)
    rotation = np.array([[c, -s, 0], [s, c, 0], [0, 0, 1]])
    pose = transform.copy()
    pose[:3, :3] = transform[:3, :3] @ rotation
    w, h = image.size
    # Inverse image warp. Crop equally in both axes to avoid black corner cues.
    scale = max(abs(c) + h / w * abs(s), abs(c) + w / h * abs(s)) * zoom
    a, b = c / scale, -s / scale
    matrix = (a, b, (1 - a) * w / 2 - b * h / 2, -b, a, b * w / 2 + (1 - a) * h / 2)
    return (
        image.transform(image.size, Image.Transform.AFFINE, matrix, Image.Resampling.BILINEAR),
        pose,
    )


def spatial_splits(groups, seed):
    unique = sorted(set(groups))
    if len(unique) < 10:
        raise ValueError("Need at least ten distinct location tiles")
    np.random.default_rng(seed).shuffle(unique)
    n = max(1, round(0.15 * len(unique)))
    test, calibration = set(unique[:n]), set(unique[n : 2 * n])
    return ["test" if g in test else "calibration" if g in calibration else "train" for g in groups]
