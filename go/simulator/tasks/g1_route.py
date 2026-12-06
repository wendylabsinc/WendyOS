"""G1 route previews on the shared floor plan using Go2's grid search."""

from collections import deque
from dataclasses import dataclass
from functools import cache
import math

import numpy as np

from navigation import NavigationRefused, _inflate, astar_grid_route
from site_route import N, ORIGIN, RES, cell_of

SITE_CLEARANCE_M = .75
LIDAR_CLEARANCE_M = .40
MIN_WALK_M = .45
MAX_WALK_M = 1.0
ARRIVAL_M = .35


def clear_segment(floor, start, goal, origin, resolution, clearance):
    """Check a swept disc against the original cells, including the endpoints."""
    radius = clearance + resolution / math.sqrt(2)
    low = np.floor((np.minimum(start, goal) - radius - origin) / resolution).astype(int)
    high = np.floor((np.maximum(start, goal) + radius - origin) / resolution).astype(int)
    if np.any(low < 0) or np.any(high >= floor.shape):
        return False
    indices = np.stack(np.meshgrid(np.arange(low[0], high[0] + 1),
                                   np.arange(low[1], high[1] + 1), indexing="ij"), axis=-1)
    relative = (indices + .5) * resolution + origin - start
    delta = goal - start
    length_squared = float(delta @ delta)
    nearest = np.clip(relative @ delta / length_squared, 0, 1)[..., None] * delta if length_squared else 0
    swept = np.linalg.norm(relative - nearest, axis=-1) <= radius
    return bool(np.all(floor[indices[..., 0], indices[..., 1]][swept]))


def clear_site_segment(floor, start, goal):
    return clear_segment(floor, start, goal, ORIGIN, RES, SITE_CLEARANCE_M)


ESCAPE_REACH_M = .60  # How far a drawing may start from her when she stands inside the margin.


def clear_robot_checked_step(fixed_floor, start, goal):
    """Check fixed geometry before the robot verifies the step with live LiDAR."""
    return clear_segment(fixed_floor, start, goal, ORIGIN, RES, LIDAR_CLEARANCE_M)


def start_clearance(floor, start):
    """Find the starting clearance, keeping the G1 body margin as a hard minimum."""
    low, high = LIDAR_CLEARANCE_M, SITE_CLEARANCE_M
    if not clear_segment(floor, start, start, ORIGIN, RES, low):
        return None
    for _ in range(12):
        mid = (low + high) / 2
        if clear_segment(floor, start, start, ORIGIN, RES, mid):
            low = mid
        else:
            high = mid
    return low


def clear_exit_segment(floor, start, goal, clearance):
    return (clearance is not None and clear_site_segment(floor, goal, goal)
            and clear_segment(floor, start, goal, ORIGIN, RES, clearance))


def obstacle_distance(points, start, goal):
    if not len(points):
        return None
    delta = goal - start
    relative = points - start
    length_squared = float(delta @ delta)
    fraction = np.clip((relative @ delta) / length_squared, 0, 1) if length_squared else np.zeros(len(relative))
    distance = np.linalg.norm(relative - fraction[:, None] * delta, axis=1)
    return float(distance.min())


@dataclass(frozen=True)
class LiveGrid:
    origin: np.ndarray
    log_odds: np.ndarray

    @classmethod
    def decode(cls, message):
        width = message.column_count
        fields = [(field.name, field.offset, field.type) for field in message.fields]
        if (message.frame_id != "odom" or not 1 <= width <= 400 or message.cell_stride != 8
                or message.row_stride != width * 8 or len(message.data) % message.row_stride
                or not 1 <= len(message.data) // message.row_stride <= 400
                or fields != [("red", 0, 1), ("green", 1, 1), ("blue", 2, 1), ("alpha", 3, 1),
                              ("log_odds", 4, 7)]):
            raise ValueError("invalid_live_lidar_grid")
        pos, quat = message.pose.position, message.pose.orientation
        origin = np.asarray([pos.x, pos.y])
        if (not np.isfinite(origin).all() or not np.allclose([quat.x, quat.y, quat.z, quat.w], [0, 0, 0, 1])
                or not np.allclose([message.cell_size.x, message.cell_size.y], [RES, RES])):
            raise ValueError("invalid_live_lidar_grid")
        data = np.frombuffer(message.data, dtype="<f4").reshape(-1, width, 2)[:, :, 1].T
        if not np.isfinite(data).all():
            raise ValueError("invalid_live_lidar_grid")
        return cls(origin, data)

    def occupied_points(self):
        return (np.argwhere(self.log_odds > .7) + .5) * RES + self.origin

    def clear(self, start, goal):
        return clear_segment(self.log_odds < -.7, start, goal, self.origin, RES, LIDAR_CLEARANCE_M)

def route_mask(floor, clearance=SITE_CLEARANCE_M):
    return ~_inflate(~floor, clearance + RES / math.sqrt(2), RES)


def avoid_crossing_mask(shape, crossings):
    """Rasterize the passages the operator has asked G1 not to cross."""
    cells = (np.indices(shape).transpose(1, 2, 0) + .5) * RES + ORIGIN
    excluded = np.zeros(shape, dtype=bool)
    for crossing in crossings:
        endpoints = np.asarray(crossing, dtype=float)
        if endpoints.shape != (2, 2) or not np.isfinite(endpoints).all():
            raise ValueError("expected two finite XY points for a passage")
        start, end = endpoints
        direction = end - start
        length_squared = float(direction @ direction)
        if length_squared < RES ** 2:
            raise ValueError("the passage line must be at least one map cell long")
        relative = cells - start
        fraction = np.clip((relative @ direction) / length_squared, 0, 1)
        distance = np.linalg.norm(relative - fraction[..., None] * direction, axis=-1)
        excluded |= distance <= RES / math.sqrt(2)
    return excluded


def cell_center(cell):
    return (np.asarray(cell) + .5) * RES + ORIGIN


def exit_points(traversable, start, goal):
    """Fully clear points within one existing G1 segment, closest to the goal first."""
    low = np.maximum(0, np.asarray(cell_of(start - MAX_WALK_M)))
    high = np.minimum(traversable.shape, np.asarray(cell_of(start + MAX_WALK_M)) + 1)
    window = traversable[low[0]:high[0], low[1]:high[1]]
    points = [goal, *[cell_center(cell) for cell in np.argwhere(window) + low]]
    return sorted((p for p in points if MIN_WALK_M <= math.dist(start, p) <= MAX_WALK_M),
                  key=lambda point: math.dist(point, goal))


def direct_site_leg(floor, fixed_floor, begin, goal, escape_margin):
    if clear_site_segment(floor, begin, goal):
        return True
    if not clear_site_segment(floor, goal, goal):
        return fixed_floor is not None and clear_site_segment(fixed_floor, begin, goal)
    return escape_margin is not None and clear_exit_segment(floor, begin, goal, escape_margin)


def nearby_step_points(floor, begin):
    low = np.maximum(0, cell_of(begin - MAX_WALK_M))
    high = np.minimum(floor.shape, np.asarray(cell_of(begin + MAX_WALK_M)) + 1)
    for x in range(low[0], high[0]):
        for y in range(low[1], high[1]):
            point = cell_center((x, y))
            if MIN_WALK_M <= math.dist(begin, point) <= MAX_WALK_M:
                yield point


def mapped_points(floor, begin):
    """Show candidate steps based on the floor plan's fixed geometry."""
    margin = start_clearance(floor, begin) if not clear_site_segment(floor, begin, begin) else None
    return [point.tolist() for point in nearby_step_points(floor, begin)
            if direct_site_leg(floor, None, begin, point, margin)]


def available_points(floor, fixed_floor, begin, rot, offset, live):
    """Check every grid endpoint in the current one-step distance band."""
    odom_start = rot.T @ (begin - offset)
    if not live.clear(odom_start, odom_start):
        return []
    margin = start_clearance(floor, begin) if not clear_site_segment(floor, begin, begin) else None
    return [point.tolist() for point in nearby_step_points(floor, begin)
            if live.clear(odom_start, rot.T @ (point - offset))
            and direct_site_leg(floor, fixed_floor, begin, point, margin)]


def occupied_site_floor(safe_floor, rot, offset, live):
    occupied = np.zeros_like(safe_floor)
    indices = np.floor(((live.occupied_points() @ rot.T + offset) - ORIGIN) / RES).astype(int)
    indices = indices[((indices >= 0) & (indices < N)).all(axis=1)]
    occupied[indices[:, 0], indices[:, 1]] = True
    return safe_floor & ~_inflate(occupied, LIDAR_CLEARANCE_M + RES / math.sqrt(2), RES)


def connected_floor(traversable, seeds):
    """Search surveyed floor through the same openings as the path planner."""
    connected = np.zeros_like(traversable)
    queue = deque()
    for x, y in seeds:
        if 0 <= x < N and 0 <= y < N and traversable[x, y] and not connected[x, y]:
            connected[x, y] = True
            queue.append((x, y))
    while queue:
        x, y = queue.popleft()
        for nx, ny in ((x + 1, y), (x - 1, y), (x, y + 1), (x, y - 1)):
            if 0 <= nx < N and 0 <= ny < N and traversable[nx, ny] and not connected[nx, ny]:
                connected[nx, ny] = True
                queue.append((nx, ny))
    return connected


def grid_spans(mask):
    """Encode contiguous cells as floor-plan row spans."""
    rows = []
    for y in np.flatnonzero(mask.any(axis=0)):
        edges = np.flatnonzero(np.diff(np.r_[False, mask[:, y], False]))
        for low, high in edges.reshape(-1, 2):
            rows.append([ORIGIN + low * RES, ORIGIN + y * RES, ORIGIN + high * RES])
    return rows


def destination_spans(traversable, first_points):
    """Compress rows of destinations reachable from any checked first step."""
    return grid_spans(connected_floor(traversable, map(cell_of, first_points)))


def floor_plan_path(floor, traversable, begin, goal):
    """Show a geometry-only path. This result cannot authorize a walk."""
    def free(cell):
        x, y = cell
        return 0 <= x < N and 0 <= y < N and bool(traversable[x, y])

    start_cell, goal_cell = cell_of(begin), cell_of(goal)
    if not free(goal_cell):
        return []
    escaping = not free(start_cell)
    if escaping:
        # She stands inside the margin (drifted, or was placed there). Start the drawing
        # from the nearest clear cell; whether she may take that first step is decided
        # by clear_robot_checked_step and by her own LiDAR, not here.
        reach = math.ceil(ESCAPE_REACH_M / RES)
        nearby = [(start_cell[0] + dx, start_cell[1] + dy)
                  for dx in range(-reach, reach + 1) for dy in range(-reach, reach + 1)]
        nearby = [cell for cell in nearby if free(cell) and math.dist(cell_center(cell), begin) <= ESCAPE_REACH_M]
        if not nearby:
            return []
        start_cell = min(nearby, key=lambda cell: math.dist(cell_center(cell), begin))
    try:
        cells = astar_grid_route(start_cell, goal_cell, free)
    except NavigationRefused:
        return []
    points = [begin, *map(cell_center, cells), goal]
    checked = points[1:] if escaping else points
    if not all(clear_segment(floor, a, b, ORIGIN, RES, LIDAR_CLEARANCE_M) for a, b in zip(checked, checked[1:])):
        return []
    return [point.tolist() for point in points]


def next_step_candidates(path):
    begin = path[0]
    prefix, travelled = [], 0.
    for a, b in zip(path, path[1:]):
        length = math.dist(a, b)
        if travelled + length > MAX_WALK_M:
            if travelled < MAX_WALK_M - .02:
                prefix.append(a + (b - a) * ((MAX_WALK_M - .02 - travelled) / length))
            break
        travelled += length
        prefix.append(b)
    return (point for point in reversed(prefix) if MIN_WALK_M <= math.dist(point, begin) <= MAX_WALK_M)


def preview_path(floor, safe_floor, begin, goal, rot, offset, live, *,
                 fixed_floor=None, fixed_safe_floor=None):
    """Preview on the surveyed floor, then qualify only the next leg with live LiDAR."""
    def odom(point):
        return rot.T @ (point - offset)

    furniture_destination = not clear_site_segment(floor, goal, goal)
    if furniture_destination:
        if fixed_floor is None or not clear_site_segment(fixed_floor, goal, goal):
            raise NavigationRefused("g1_goal_clearance")
        if not live.clear(odom(goal), odom(goal)):
            raise NavigationRefused("g1_next_leg_unverified")
    if math.dist(begin, goal) <= ARRIVAL_M:
        return [begin.tolist()], None, "arrived"

    def site_segment(a, b):
        if clear_site_segment(floor, a, b):
            return True
        return (furniture_destination and clear_site_segment(fixed_floor, a, b)
                and live.clear(odom(a), odom(b)))

    if MIN_WALK_M <= math.dist(begin, goal) <= MAX_WALK_M and live.clear(odom(begin), odom(goal)):
        margin = start_clearance(floor, begin) if not clear_site_segment(floor, begin, begin) else None
        if direct_site_leg(floor, fixed_floor, begin, goal, margin):
            return [begin.tolist(), goal.tolist()], goal.tolist(), None

    traversable = occupied_site_floor(safe_floor, rot, offset, live)

    goal_cell = cell_of(goal)

    @cache
    def free(cell):
        x, y = cell
        if not (0 <= x < N and 0 <= y < N):
            return False
        if traversable[x, y]:
            return True
        if not furniture_destination:
            return False
        if cell == goal_cell:
            return True  # The exact goal already passed the fixed-floor and live checks.
        point = odom(cell_center(cell))
        return bool(fixed_safe_floor[x, y] and live.clear(point, point))

    if not free(goal_cell):
        raise NavigationRefused("no_known_free_route")

    odom_start = odom(begin)
    def path_from(point):
        if not free(cell_of(point)):
            raise NavigationRefused("no_known_free_route")
        cells = astar_grid_route(cell_of(point), goal_cell, free)
        path = [point, *map(cell_center, cells[1:-1]), goal]
        if not all(site_segment(a, b) for a, b in zip(path, path[1:])):
            raise NavigationRefused("no_known_free_route")
        return path

    def route_from_checked_step(narrow_start):
        margin = start_clearance(floor, begin) if narrow_start else None
        if not live.clear(odom_start, odom_start) or (narrow_start and margin is None):
            return None
        candidates = traversable if furniture_destination else connected_floor(traversable, (goal_cell,))
        for point in exit_points(candidates, begin, goal):
            if not direct_site_leg(floor, fixed_floor, begin, point, margin) or not live.clear(odom_start, odom(point)):
                continue
            try:
                path = path_from(point)
            except NavigationRefused:
                continue
            return [p.tolist() for p in [begin, *path]], point.tolist(), None

    if not site_segment(begin, begin):
        checked = route_from_checked_step(narrow_start=True)
        if checked:
            return checked
        raise NavigationRefused("g1_next_leg_unverified")

    try:
        path = path_from(begin)
    except NavigationRefused:
        checked = route_from_checked_step(narrow_start=False)
        if checked:
            return checked
        raise
    for point in next_step_candidates(path):
        if site_segment(begin, point) and live.clear(odom_start, odom(point)):
            return [p.tolist() for p in path], point.tolist(), None
    checked = route_from_checked_step(narrow_start=False)
    if checked:
        return checked
    return [p.tolist() for p in path], None, "g1_next_leg_unverified"
