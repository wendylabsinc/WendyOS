"""Triangle targets derived from measured poses and an admitted floor map."""
from __future__ import annotations

import itertools
import math

import numpy as np


MIN_SPACING_M = 1.5
ARRIVAL_TOLERANCE_M = .10


def _point(value):
    point = np.asarray(value, dtype=float)
    if point.shape not in ((2,), (3,)) or not np.isfinite(point).all():
        raise ValueError('formation requires finite measured positions')
    return point[:2]


def triangle_goals(blueprint, robots, spacing_m, other_positions=()):
    """Return three horizontal targets, without changing robot state or authority.

    The runtime must admit fresh estimates before calling and recheck clearance
    while moving. This search selects destinations; LiDAR routing owns travel.
    """
    if (isinstance(spacing_m, bool) or not isinstance(spacing_m, (int, float))
            or not math.isfinite(spacing_m) or not MIN_SPACING_M <= spacing_m <= 3.):
        raise ValueError('triangle spacing must be 1.5..3 metres to retain robot clearance')
    if (len(robots) != 3 or len({r['id'] for r in robots}) != 3
            or any(r['kind'] not in ('go2', 'drone') for r in robots)
            or sum(r['kind'] == 'drone' for r in robots) > 1):
        raise ValueError('a triangle requires three distinct robots and at most one drone')
    starts = np.array([_point(r['position_m']) for r in robots])
    outsiders = np.array([_point(p) for p in other_positions]).reshape(-1, 2)
    bounds = np.array([blueprint['bounds'][k] for k in ('x', 'y')], dtype=float)
    if bounds.shape != (2, 2) or not np.isfinite(bounds).all() or np.any(bounds[:, 0] >= bounds[:, 1]):
        raise ValueError('formation requires finite map bounds')
    # Keep the entire footprint inside the admitted map, including the final
    # controller tolerance. Rotated boxes retain their authored geometry.
    lo, hi = bounds[:, 0]+.65, bounds[:, 1]-.65
    boxes = []
    for box in blueprint.get('objects', []):
        center = _point(box['position'])
        size = _point(box['half_size'])
        yaw = float(box.get('yaw', 0.))
        if np.any(size <= 0.) or not math.isfinite(yaw):
            raise ValueError('formation requires finite map geometry')
        c, s = math.cos(yaw), math.sin(yaw)
        boxes.append((center, size+.65, np.array([[c, -s], [s, c]])))

    def clear(points):
        if np.any(points < lo) or np.any(points > hi):
            return False
        for center, size, rotation in boxes:
            if np.any(np.all(np.abs((points-center)@rotation) < size, axis=1)):
                return False
        if len(outsiders) and np.any(np.linalg.norm(points[:, None]-outsiders[None, :], axis=2) < 1.5):
            return False
        return True

    centroid = starts.mean(axis=0)
    # Search around the observed group and across the admitted map. Neither a
    # scene name nor a robot ID determines a destination.
    axes = [np.arange(lo[i], hi[i]+.001, .3) for i in range(2)]
    centers = [np.clip(centroid, lo, hi), *itertools.product(*axes)]
    centers.sort(key=lambda center: float(np.linalg.norm(np.asarray(center)-centroid)))
    radius = spacing_m/math.sqrt(3.)
    best = None
    for center in centers:
        center = np.asarray(center)
        for angle in np.linspace(0., 2*math.pi/3, 12, endpoint=False):
            angles = angle+np.arange(3)*2*math.pi/3
            vertices = center+radius*np.c_[np.cos(angles), np.sin(angles)]
            if not clear(vertices):
                continue
            for assignment in itertools.permutations(range(3)):
                goals = vertices[list(assignment)]
                # Ground robots move before an assigned drone can take off.
                # Avoid destinations occupied by any other member at launch.
                if any(robots[i]['kind'] == 'go2' and
                       any(np.linalg.norm(goals[i]-starts[j]) < 1.3 for j in range(3) if j != i)
                       for i in range(3)):
                    continue
                score = float(np.sum(np.linalg.norm(goals-starts, axis=1))+.15*np.linalg.norm(center-centroid))
                if best is None or score < best[0]:
                    best = score, goals.copy()
    if best is None:
        raise ValueError('no clear triangle fits the current measured robot positions and map')
    return {'goals': {r['id']: best[1][i].tolist() for i, r in enumerate(robots)},
            'spacing_m': float(spacing_m), 'arrival_tolerance_m': ARRIVAL_TOLERANCE_M,
            'frame': blueprint.get('frame', 'admitted map frame')}
