"""Simulation-only navigation decisions from measured pose and live clearances."""
import math


def viewpoint_direction(clearance, distance=.25):
    # Require the entire planned translation plus the unchanged stopping gap.
    candidates = [(clearance(a), a) for a in (0., math.pi, math.pi/2, -math.pi/2)]
    available = [(gap, angle) for gap, angle in candidates if gap >= .60+distance]
    if not available:
        raise ValueError('No observed direction clears the bounded viewpoint movement')
    # Prefer forward when it is safe, otherwise choose the largest observed gap.
    if candidates[0][0] >= .60+distance:
        return 0.
    return max(available, key=lambda item: item[0])[1]


def translation_progress(origin, current, direction):
    angle = origin[2]+direction
    dx, dy = current[0]-origin[0], current[1]-origin[1]
    return dx*math.cos(angle)+dy*math.sin(angle), -dx*math.sin(angle)+dy*math.cos(angle)


def waypoint_velocity(dx, dy, yaw, *, speed=.3, arrival_radius=.19):
    """Follow a waypoint in body coordinates without an unnecessary pivot."""
    distance = math.hypot(dx, dy)
    if distance <= arrival_radius:
        return 0., 0., 0.
    c, s = math.cos(yaw), math.sin(yaw)
    magnitude = speed if arrival_radius < .1 else min(speed, .8*distance)
    return magnitude*(dx*c+dy*s)/distance, magnitude*(-dx*s+dy*c)/distance, 0.


def scan_clearance(ranges, angle_min, angle_increment, offset, direction, width=.45):
    """Measure a body-frame sector after applying the sensor extrinsic offset."""
    import numpy as np
    ranges = np.asarray(ranges, dtype=float)
    angles = angle_min + np.arange(len(ranges))*angle_increment
    valid = np.isfinite(ranges) & (ranges > 0)
    body_ranges, body_angles = ranges.copy(), angles.copy()
    x = ranges[valid]*np.cos(angles[valid])+offset[0]
    y = ranges[valid]*np.sin(angles[valid])+offset[1]
    body_ranges[valid] = np.hypot(x,y)
    body_angles[valid] = np.arctan2(y,x)
    sector = np.abs(np.angle(np.exp(1j*(body_angles-direction)))) < width
    selected = body_ranges[sector & valid]
    return float(selected.min()) if selected.size >= max(3, sector.sum()*.45) else 0.


def smooth_grid_path(path, cells):
    """Remove grid detours only through free cells, including diagonal corners."""
    def visible(a, b):
        samples = max(abs(b[0]-a[0]), abs(b[1]-a[1]))*4
        previous = a
        for index in range(1, samples+1):
            cell = tuple(round(a[k]+(b[k]-a[k])*index/samples) for k in (0,1))
            if cell not in cells:
                return False
            if cell[0] != previous[0] and cell[1] != previous[1]:
                if (previous[0],cell[1]) not in cells or (cell[0],previous[1]) not in cells:
                    return False
            previous = cell
        return True
    points = []
    index = 0
    while index < len(path)-1:
        end = len(path)-1
        while end > index+1 and not visible(path[index], path[end]):
            end -= 1
        points.append(path[end])
        index = end
    return points or [path[-1]]
