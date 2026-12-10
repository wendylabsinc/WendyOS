"""Route preview on an imported room scan, from Go2's LiDAR placement.

Read-only. Given a clicked point in scan coordinates (site X / -Z, metres) this
answers "what route would Go2 take, or why not". It issues no robot command,
creates no navigation plan and is never returned by ``read_map()``.

Inputs and what each is trusted for:

* Scan floor, walls and furniture: where the floor is and what was there when
  the room was scanned. Grown by the placement margin, because the placement
  of Go2 on the scan is a LiDAR wall fit and has not been surveyed.
* The mapper's own occupancy grid (``/navigation/snapshot``): what its LiDAR
  has seen as free floor and as obstacle, ray-traced from live sweeps, with
  the pose, SLAM health and explorer state from the same instant. It is in
  Go2's frame, so the placement error does not move it relative to Go2.
* A scan floor cell is free only where that grid says free. Its unknown cells
  stay unknown, and unknown blocks exactly like an obstacle.
* Doors: a scan door or operator-confirmed doorway is passable only while its
  state is ``open``. Closed and unknown doors block.

The route itself comes from ``navigation.MapGrid`` with the planner's existing
clearance, so a preview is the route the navigation path would plan.
"""
import base64
from collections import deque
import hashlib
import math
import uuid

import numpy as np
from PIL import Image, ImageDraw, ImageFilter

from navigation import (
    DOOR_LINEUP_LATERAL_M, DOORWAY_FLANK_MIN_M, ESCAPE_CLEARANCE_M, OVERSHOOT_M,
    MapGrid, NavigationRefused, Navigator, flank_ranges,
)

RES, N, ORIGIN = .1, 320, -16.
MAX_MAP_AGE_S = 10.
SUBSAMPLE_M = (-.05, 0., .05)
# Go2 is 0.31 m wide. It goes through a doorway on the controller's forward_doorway step, which checks the swept
# corridor ahead and both flanks (0.22 m) instead of the 0.50 m all-direction range, so the opening LiDAR sees has
# to be this wide. The planner lines Go2 up with the measured centre of the opening first (navigation.py).
MIN_DOOR_FREE_WIDTH_M = .7
LEG_M = .25


def door_free_width(door, live, transform):
    """Width in metres of the opening the mapper's LiDAR has seen at a door, or None while it has not seen it."""
    opening = door_opening(door, live, transform)
    return opening and opening['width_m']


def door_opening(door, live, transform):
    """The opening the mapper's LiDAR has seen at a door: {width_m, centre_xy_m, normal}, or None while unseen.

    Read from the mapper's own grid (Go2's frame) along the door line and four parallels up to 0.2 m either side,
    so a placement error of that size still crosses the wall. The narrowest measured line counts as the width; the
    centre is the middle of the free run, so it is where LiDAR sees the gap and not where the scan drew the door."""
    if 'a' not in door or 'b' not in door:
        return None
    a, b = np.asarray(door['a'], dtype=float), np.asarray(door['b'], dtype=float)
    span = float(np.linalg.norm(b - a))
    if not span > .1:
        return None
    along = (b - a) / span
    across = np.array([-along[1], along[0]])
    c, s = math.cos(transform['yaw_rad']), math.sin(transform['yaw_rad'])
    t = np.arange(-.3, span + .3 + 1e-9, .05)
    widths, middles = [], []
    for offset in (-.2, -.1, 0., .1, .2):
        site = a + along * t[:, None] + across * offset
        cells = np.floor(((site - transform['translation_xy_m']) @ np.array([[c, -s], [s, c]]) - ORIGIN) / RES).astype(int)
        inside = ((cells >= 0) & (cells < N)).all(1)
        value = np.zeros(len(t), dtype=np.uint8)
        value[inside] = live[cells[inside, 0], cells[inside, 1]]
        within = (t >= 0) & (t <= span)
        if np.mean(value[within] == 0) > .3:
            continue        # this line is mostly unseen: no measurement
        best = run = end = 0
        for index, free in enumerate(value == 1):
            run = run + 1 if free else 0
            if run > best:
                best, end = run, index
        widths.append(best * .05)
        if best:
            middles.append(float(t[end - best + 1] + t[end]) / 2)
    if not widths:
        return None
    width = round(min(widths), 2)
    if not middles or not width > 0:
        return {'width_m': width, 'centre_xy_m': None, 'normal': None}
    centre = a + along * float(np.median(middles))
    return {'width_m': width, 'centre_xy_m': [round(float(centre[0]), 3), round(float(centre[1]), 3)],
            'normal': [round(float(across[0]), 4), round(float(across[1]), 4)]}


# From further than this an opening is seen at a slant and reads narrower than it is: it is judged at the line-up point.
DOOR_JUDGE_M = 1.2
LANE_REACH_M = .9            # a lane is checked this far either side of the door line
LANE_MIN_CLEAR_M = .22       # centre line to the nearest LiDAR return: what the controller's flank check needs


def door_lane(opening, obstacles):
    """The straight line through an opening with the most room, from what LiDAR sees now.

    Square through the middle unless something stands in that line (a door leaf not fully open, a box just inside):
    then up to 0.1 m off centre and 15 degrees askew. obstacles: centres of the mapper's occupied cells, in scan
    coordinates (its own cells, not the coarser copy on the scan grid, which draws every jamb a cell fatter). Returns
    the opening with centre_xy_m and normal replaced by the lane's, plus lane_clearance_m; passable only from
    LANE_MIN_CLEAR_M."""
    centre, normal = np.asarray(opening['centre_xy_m'], dtype=float), np.asarray(opening['normal'], dtype=float)
    along = np.array([-normal[1], normal[0]])
    obstacles = np.asarray(obstacles, dtype=float).reshape(-1, 2)
    obstacles = obstacles[np.linalg.norm(obstacles - centre, axis=1) <= LANE_REACH_M + .7]
    steps = np.arange(-LANE_REACH_M, LANE_REACH_M + 1e-9, .05)
    best = None
    for degrees in (0, -5, 5, -10, 10, -15, 15):
        turn = math.radians(degrees)
        heading = normal * math.cos(turn) + along * math.sin(turn)
        for offset in (0., -.05, .05, -.1, .1):
            start = centre + along * offset
            if len(obstacles):
                points = start + steps[:, None] * heading
                clear = float(np.min(np.linalg.norm(points[:, None, :] - obstacles[None, :, :], axis=2))) - RES / 2
            else:
                clear = 2.
            # Square through the middle wins unless another line is clearly roomier.
            score = min(clear, .6) - .004 * abs(degrees) - .3 * abs(offset)
            if best is None or score > best[0] + 1e-9:
                best = (score, clear, start, heading)
    _, clear, start, heading = best
    return {**opening, 'door_centre_xy_m': opening['centre_xy_m'], 'door_normal': opening['normal'],
            'centre_xy_m': [round(float(start[0]), 3), round(float(start[1]), 3)],
            'normal': [round(float(heading[0]), 4), round(float(heading[1]), 4)], 'lane_clearance_m': round(clear, 2)}


def _pixels(points):
    return [tuple((np.asarray(p[:2], dtype=float) - ORIGIN) / RES) for p in points]


def _grow(mask, metres):
    cells = math.ceil(metres / RES - 1e-9)
    if cells <= 0:
        return mask.copy()
    return np.asarray(Image.fromarray(mask.astype('uint8') * 255).filter(ImageFilter.MaxFilter(2 * cells + 1))) > 0


def cell_of(xy):
    return (math.floor((xy[0] - ORIGIN) / RES), math.floor((xy[1] - ORIGIN) / RES))


class SiteRouter:
    def __init__(self, preview, clearance=.55, pose_margin_m=.15, allow_unseen_global=False, min_door_width_m=MIN_DOOR_FREE_WIDTH_M):
        if preview.get('schema') != 'wendy.site-preview.v1':
            raise ValueError('site_preview_schema_invalid')
        if not .55 <= clearance <= 1 or not .05 <= pose_margin_m <= .3:
            raise ValueError('site_route_margin_invalid')
        self.identity = {k: preview[k] for k in ('site_id', 'model_revision', 'model_sha256')}
        self.clearance, self.pose_margin = clearance, pose_margin_m
        self.allow_unseen_global = bool(allow_unseen_global)
        if not .6 <= min_door_width_m <= 2.:
            raise ValueError('site_route_door_width_invalid')
        self.min_door_width = float(min_door_width_m)
        floors = [m for m in preview['meshes'] if m['category'] == 'Floor']
        if not floors:
            raise ValueError('site_floor_missing')
        floor_z = max(v[2] for m in floors for v in m['vertices'])
        floor, static, walls = Image.new('L', (N, N)), Image.new('L', (N, N)), Image.new('L', (N, N))
        self.door_masks = {}
        doors = 0
        for mesh in preview['meshes']:
            vertices = np.asarray(mesh['vertices'], dtype=float)
            if vertices.ndim != 2 or vertices.shape[1] != 3 or not np.isfinite(vertices).all() or np.any(abs(vertices) >= 16):
                raise ValueError('site_geometry_outside_grid')
            category = str(mesh.get('category', ''))
            target = static
            if category.startswith('Door'):
                # Same numbering as go2_localization.WallField, so door states line up.
                target = Image.new('L', (N, N))
                self.door_masks[str(mesh.get('id', doors))] = target
                doors += 1
            draw = ImageDraw.Draw(floor if category == 'Floor' else target)
            for triangle in mesh['triangles']:
                points = vertices[triangle]
                pixels = _pixels(points)
                if category == 'Floor':
                    if max(abs(points[:, 2] - floor_z)) < .03:
                        draw.polygon(pixels, fill=255)
                elif points[:, 2].max() > floor_z + .05 and points[:, 2].min() < floor_z + 1.2:
                    draw.polygon(pixels, fill=255)
                    draw.line(pixels + pixels[:1], fill=255, width=3)
                    if category.startswith(('Wall', 'Window', 'Door')):
                        ImageDraw.Draw(walls).line(pixels + pixels[:1], fill=255, width=3)
        self.floor = np.asarray(floor).T > 0
        self.static = np.asarray(static).T > 0
        self.walls = np.asarray(walls).T > 0          # walls, windows and door leaves only: which room is which
        self.door_masks = {k: np.asarray(v).T > 0 for k, v in self.door_masks.items()}

    @staticmethod
    def door_band(door, width_cells=5):
        band = Image.new('L', (N, N))
        ImageDraw.Draw(band).line(_pixels([door['a'], door['b']]), fill=255, width=width_cells)
        return np.asarray(band).T > 0

    def doors_in_the_way(self, door_info, start, goal):
        """The doors between two points that Go2 may not use, nearest to ``start`` first; [] when none is needed.

        Topology of the scan only (walls and doors, no furniture, LiDAR or clearance). It names the door for a
        refusal and never makes anything passable."""
        def reach(doors):
            shut = self.walls.copy()
            for door in door_info:
                if 'a' not in door or 'b' not in door:
                    continue
                if any(door is d for d in doors):
                    shut &= ~self.door_band(door, 7)
                else:
                    # Scan walls do not always meet at a doorway. A door that is not in use is sealed a little past both jambs.
                    a, b = np.asarray(door['a'], dtype=float), np.asarray(door['b'], dtype=float)
                    along = (b - a) / max(float(np.linalg.norm(b - a)), .1)
                    shut |= self.door_band({'a': a - .3 * along, 'b': b + .3 * along}, 5)
            first, last = cell_of(start), cell_of(goal)
            if not all(0 <= v < N for v in (*first, *last)):
                return None
            # An object may sit on a wall cell or just off the floor edge: then any floor cell within 0.3 m of it will do.
            ends = {last} if self.floor[last] and not shut[last] else {
                (last[0] + dx, last[1] + dy) for dx in range(-3, 4) for dy in range(-3, 4)
                if 0 <= last[0] + dx < N and 0 <= last[1] + dy < N and self.floor[last[0] + dx, last[1] + dy] and not shut[last[0] + dx, last[1] + dy]}
            parent, queue = {first: None}, deque([first])
            while queue:
                cur = queue.popleft()
                if cur in ends:
                    path = [cur]
                    while parent[path[-1]] is not None:
                        path.append(parent[path[-1]])
                    return path[::-1]
                for dx, dy in ((1, 0), (-1, 0), (0, 1), (0, -1)):
                    nxt = (cur[0] + dx, cur[1] + dy)
                    if 0 <= nxt[0] < N and 0 <= nxt[1] < N and nxt not in parent and self.floor[nxt] and not shut[nxt]:
                        parent[nxt] = cur
                        queue.append(nxt)
            return None
        if reach([d for d in door_info if d['passable']]) is not None:
            return []
        path = reach(door_info)
        if path is None:
            return []
        found = []
        for door in door_info:
            if door['passable'] or 'a' not in door:
                continue
            band = self.door_band(door, 9)
            hit = next((i for i, c in enumerate(path) if band[c]), None)
            if hit is not None:
                found.append((hit, door))
        return [door for _, door in sorted(found, key=lambda item: item[0])]

    def layers(self, doors, live, transform, open_all_doors=False, pose_xy=None, camera_obstacles=None):
        """Occupancy on the scan grid. doors: go2_localization door states; live: the mapper's
        grid (0 unknown, 1 free, 2 occupied) in Go2's frame; transform: Go2 frame to scan;
        camera_obstacles: optional (N, N) bool mask of live dynamic roadblocks from room cameras."""
        static = self.static.copy()
        passable_doors = []
        door_throat = np.zeros((N, N), dtype=bool)
        door_info, measured, provisional = [], [], []
        for door in doors:
            state = door.get('state')
            opening = None if state == 'closed' else door_opening(door, live, transform)
            width = opening and opening['width_m']
            near = pose_xy is None or 'a' not in door or math.dist(pose_xy, [(door['a'][0] + door['b'][0]) / 2, (door['a'][1] + door['b'][1]) / 2]) <= DOOR_JUDGE_M
            # Seen filled, or all but, it is shut whatever the distance.
            narrow = width is not None and width < self.min_door_width and (near or width < .35)
            # Go2 standing in the opening is proof it fits; from there LiDAR sees the jambs at a slant and partly inside
            # its blind spot, so the width reads short. It is not re-judged too narrow, or Go2 would be stranded in it.
            within = False
            lined_up = near
            if pose_xy is not None and opening and opening.get('centre_xy_m'):
                dx, dy = pose_xy[0] - opening['centre_xy_m'][0], pose_xy[1] - opening['centre_xy_m'][1]
                nx, ny = opening['normal']
                lateral = abs(-dx * ny + dy * nx)
                within = abs(dx * nx + dy * ny) < .65 and lateral <= max(width, .5) / 2 + .1
                lined_up = near and lateral <= DOOR_LINEUP_LATERAL_M
            if within and width >= .45:
                narrow = False
            # Free returns measure geometry, not the operator's door state.
            # Global unseen-floor routing must not authorize an unknown door.
            passable = state == 'open' and not narrow
            door_info.append({**{k: door[k] for k in ('id', 'name', 'state', 'a', 'b') if k in door}, 'free_width_m': width,
                              'required_width_m': self.min_door_width, 'passable': passable,
                              'blocked_because': None if passable else 'door_closed' if state == 'closed'
                              else 'doorway_too_narrow' if narrow else 'door_not_known_open'})
            is_open = open_all_doors or passable
            leaf = self.door_masks.get(str(door.get('id')))
            if is_open:
                static &= ~self.door_band(door, width_cells=7 if self.allow_unseen_global else 5)
                if 'a' in door and 'b' in door:
                    passable_doors.append([list(door['a']), list(door['b'])])
                    door_throat |= self.door_band(door, width_cells=13)
                    if passable and opening and opening['centre_xy_m'] and (width >= self.min_door_width or within):
                        measured.append((door_info[-1], {'id': str(door.get('id')), 'name': door.get('name'), **opening}, within, lined_up))
                    elif passable and self.allow_unseen_global:
                        # Not measured yet, or only from afar: Go2 may walk up to it and face it, no further.
                        a, b = np.asarray(door['a'], dtype=float), np.asarray(door['b'], dtype=float)
                        span = float(np.linalg.norm(b - a))
                        if span > .1:
                            door_info[-1]['provisional'] = True
                            provisional.append({'id': str(door.get('id')), 'name': door.get('name'), 'provisional': True, 'width_m': round(span, 2),
                                                'centre_xy_m': [round(float(v), 3) for v in (a + b) / 2],
                                                'normal': [round(float(-(b - a)[1] / span), 4), round(float((b - a)[0] / span), 4)]})
            elif leaf is not None:
                static |= leaf
        for key, leaf in self.door_masks.items():
            if not any(str(d.get('id')) == key for d in doors):
                static |= leaf        # a scan door nobody reported on stays shut
        # In strict mode, grow static walls by pose_margin; in cross-room mode, keep raw 10 cm walls
        # so navigation.py can apply a single clean clearance gradient (0.55 m preferred, 0.35 m aisle, 0.25 m door throat)
        # without double-inflating narrow 1.0–1.3 m studio aisles shut.
        scan_blocked = static if self.allow_unseen_global else _grow(static, self.pose_margin)
        floor = self.floor if self.allow_unseen_global else ~_grow(~self.floor, self.pose_margin)
        c, s = math.cos(transform['yaw_rad']), math.sin(transform['yaw_rad'])
        turn = np.array([[c, -s], [s, c]])
        # The mapper's grid is turned relative to the scan's. Each scan cell reads the mapper grid at nine
        # points 5 cm apart: it is a LiDAR obstacle if any of them is, and seen free only if all of them are.
        # Every occupied mapper cell contains at least one such point of the scan cell its centre falls in, so
        # none is lost; a blanket one-cell growth of every obstacle (0.1 m off each side of every gap) is not needed.
        # Only scan cells at or next to a cell holding the centre of a known mapper cell can read anything but unknown.
        known = np.argwhere(live != 0)
        near = np.zeros((N, N), dtype=bool)
        if len(known):
            placed = np.floor(((ORIGIN + (known + .5) * RES) @ turn.T + transform['translation_xy_m'] - ORIGIN) / RES).astype(int)
            placed = placed[((placed >= 0) & (placed < N)).all(1)]
            near[placed[:, 0], placed[:, 1]] = True
            near = _grow(near, RES)
        index = np.argwhere(near)
        occupied = np.zeros(len(index), dtype=bool)
        clear = np.ones(len(index), dtype=bool)
        for ox in SUBSAMPLE_M:
            for oy in SUBSAMPLE_M:
                slam = (ORIGIN + (index + .5) * RES + [ox, oy] - transform['translation_xy_m']) @ turn
                cells = np.floor((slam - ORIGIN) / RES).astype(int)
                inside = ((cells >= 0) & (cells < N)).all(1)
                value = np.zeros(len(index), dtype=np.uint8)
                value[inside] = live[cells[inside, 0], cells[inside, 1]]
                occupied |= value == 2
                clear &= value == 1
        lidar, seen = np.zeros((N, N), dtype=bool), np.zeros((N, N), dtype=bool)
        lidar[index[:, 0], index[:, 1]] = occupied
        seen[index[:, 0], index[:, 1]] = clear
        # The way through each measured opening. One with something standing in every line through it is not walked.
        door_crossings = list(provisional)
        hits = (ORIGIN + (np.argwhere(live == 2) + .5) * RES) @ turn.T + transform['translation_xy_m'] if measured else None
        for info, opening, within, lined_up in measured:
            lane = door_lane(opening, hits)
            info['lane_clearance_m'] = lane['lane_clearance_m']
            # The controller checks each step when Go2 is already in the opening. An obstructed lane from an oblique
            # view must be checked again at the line-up point. A provisional lane only permits approaching and facing it.
            if lane['lane_clearance_m'] >= LANE_MIN_CLEAR_M or within:
                door_crossings.append(lane)
            elif not lined_up and self.allow_unseen_global:
                info['provisional'] = True
                door_crossings.append({**opening, 'provisional': True})
            else:
                info.update(passable=False, blocked_because='doorway_obstructed')
                if 'a' in info and 'b' in info:
                    passable_doors[:] = [seg for seg in passable_doors if seg != [list(info['a']), list(info['b'])]]
                    scan_blocked = scan_blocked | self.door_band({'a': info['a'], 'b': info['b']}, 3)
        camera = np.asarray(camera_obstacles, dtype=bool) if camera_obstacles is not None else np.zeros((N, N), dtype=bool)
        return {'floor': floor, 'scan_blocked': scan_blocked, 'lidar': lidar, 'camera': camera, 'seen': seen,
                'free': floor & ~scan_blocked & ~lidar & ~camera & seen, 'passable_doors': passable_doors, 'door_info': door_info,
                'door_crossings': door_crossings}

    def snapshot(self, layers, pose, age_s, slam_health, scans, epoch, explorer=None):
        cells = np.zeros((N, N), dtype=np.uint8)
        camera = layers.get('camera')
        blocked = layers['scan_blocked'] | layers['lidar'] | ~layers['floor']
        if camera is not None:
            blocked = blocked | camera
        cells[blocked] = 2
        cells[layers['free']] = 1
        raw = cells.tobytes()
        # Live LiDAR is in Go2's body frame (no placement error). If live LiDAR, seen floor, and
        # scan floor all clear ESCAPE_CLEARANCE_M around Go2, don't double-charge pose_margin_m
        # during the tight-start escape prefix (normal 0.55 m routing still keeps full pose_margin_m).
        live_blocked = layers['lidar'] | ~layers['seen'] | ~layers['floor']
        gx, gy = cell_of([pose['x'], pose['y']])
        rad = math.ceil(ESCAPE_CLEARANCE_M / RES)
        live_escape_ok = 0 <= gx < N and 0 <= gy < N and bool(layers['free'][gx, gy])
        if live_escape_ok:
            for dx in range(-rad, rad + 1):
                for dy in range(-rad, rad + 1):
                    if math.hypot(dx, dy) * RES > ESCAPE_CLEARANCE_M + 1e-9:
                        continue
                    nx, ny = gx + dx, gy + dy
                    if not (0 <= nx < N and 0 <= ny < N) or live_blocked[nx, ny]:
                        live_escape_ok = False
                        break
                if not live_escape_ok:
                    break
        site_meta = {**self.identity, 'pose_source': 'lidar_placement_unsurveyed', 'pose_margin_m': self.pose_margin}
        if self.allow_unseen_global:
            site_meta['allow_unseen_global'] = True
            site_meta['passable_doors'] = layers.get('passable_doors', [])
            site_meta['door_crossings'] = layers.get('door_crossings', [])
        if live_escape_ok:
            site_meta['live_escape_clearance_m'] = max(.15, round(ESCAPE_CLEARANCE_M - self.pose_margin - RES, 2))
        return {'schema': 'wendy.go2-map.v1', 'map_epoch': epoch, 'scan_id': scans, 'age_s': age_s,
                'slam_health': slam_health, 'explorer': explorer, 'pose': pose,
                'grid': {'width': N, 'height': N, 'encoding': 'base64-uint8-x-major', 'resolution_m': RES,
                         'origin_xy_m': [ORIGIN, ORIGIN], 'data': base64.b64encode(raw).decode(),
                         'sha256': hashlib.sha256(raw).hexdigest()},
                'site_route': site_meta}

    def goal_reason(self, layers, goal):
        """Why a clicked point is not a place Go2 may stand, or None."""
        c = cell_of(goal)
        if not (0 <= c[0] < N and 0 <= c[1] < N) or not self.floor[c]:
            return 'goal_off_floor'
        if layers['scan_blocked'][c] or not layers['floor'][c]:
            return 'goal_in_wall_or_furniture'
        if layers['lidar'][c]:
            return 'goal_on_lidar_obstacle'
        if layers.get('camera') is not None and layers['camera'][c]:
            return 'goal_on_camera_obstacle'
        if not self.allow_unseen_global and not layers['seen'][c]:
            return 'goal_not_seen_by_lidar'
        return None

    def route(self, snapshot, goal, keep_clear=None):
        grid = MapGrid(snapshot, self.clearance, require_idle_owner=False)
        if keep_clear:        # (point, radius): a pinned object Go2 must stop short of
            Navigator.reserve_target(grid, *keep_clear)
        cells = grid.route(grid.cell(*goal))
        points = [[snapshot['pose']['x'], snapshot['pose']['y']], *[grid.point(c) for c in cells[1:]]]
        return points, sum(math.dist(a, b) for a, b in zip(points, points[1:])), grid


class PlacementEpoch:
    """A stable identity for one placement. Changes when the placement is lost, moves, or the mapper restarts."""

    def __init__(self, identity):
        self.identity, self.anchor, self.scans, self.generation = identity, None, None, 0
        self.mapper_epoch = None

    def current(self, transform, scans, mapper_epoch):
        # Preview and progress may fetch snapshots concurrently. A late
        # response from the same mapper map cannot invalidate an active plan.
        if mapper_epoch == self.mapper_epoch and self.scans is not None and scans < self.scans:
            raise NavigationRefused('go2_pose_stale')
        moved = self.anchor is None or (
            math.dist(transform['translation_xy_m'], self.anchor['translation_xy_m']) > .1
            or abs(math.atan2(math.sin(transform['yaw_rad'] - self.anchor['yaw_rad']),
                              math.cos(transform['yaw_rad'] - self.anchor['yaw_rad']))) > math.radians(2))
        if moved or mapper_epoch != self.mapper_epoch:
            self.anchor = {'yaw_rad': transform['yaw_rad'], 'translation_xy_m': list(transform['translation_xy_m'])}
            self.generation += 1
        self.scans, self.mapper_epoch = scans, mapper_epoch
        name = '/'.join([self.identity['site_id'], self.identity['model_sha256'], str(self.generation),
                         '%.4f/%.3f/%.3f' % (self.anchor['yaw_rad'], *self.anchor['translation_xy_m'])])
        return str(uuid.uuid5(uuid.NAMESPACE_URL, 'wendy-go2-placement/' + name))

    def void(self):
        self.anchor = None


def refusal(base, reason, **details):
    return {**base, 'status': 'refused', 'reason': reason, 'path_m': [], **details}


REASONS = {'goal_not_traversable': 'goal_too_close_to_obstacle', 'map_stale': 'go2_pose_stale',
           'start_clearance_not_mapped': 'go2_too_close_to_obstacle_or_unseen_floor',
           'localization_unhealthy': 'go2_slam_unhealthy', 'competing_mapper_owner': 'go2_explorer_not_idle',
           'map_contract_missing': 'go2_pose_unavailable', 'grid_integrity_failed': 'go2_pose_unavailable'}


def compose(router, epochs, placement, source, door_states, camera_obstacles=None):
    """Go2's pose and the occupancy around it on the scan grid, or NavigationRefused.

    placement: Go2Localization.navigation_input(); source: the mapper's atomic
    ``wendy.go2-map.v1`` snapshot. ``snapshot()`` of the result is the same contract in scan coordinates.
    """
    transform = placement.get('transform')
    if placement.get('state') != 'placed' or transform is None:
        epochs.void()
        raise NavigationRefused('go2_not_placed')
    if placement.get('link_down') or placement.get('map_age_s') is None or placement['map_age_s'] > MAX_MAP_AGE_S:
        raise NavigationRefused('go2_map_stale')
    # A placement reloaded from disk has not been matched against the mapper's current map. After a mapper
    # restart it can be wrong by metres while still looking "placed", so it is never planned on.
    if not placement.get('confidence'):
        raise NavigationRefused('go2_placement_not_checked')
    if not isinstance(source, dict) or source.get('schema') != 'wendy.go2-map.v1':
        raise NavigationRefused('go2_pose_unavailable')
    health = source.get('slam_health')
    # While the mapper rejects scans it holds the pose still but keeps reporting it as fresh.
    if not isinstance(health, dict) or health.get('consecutive_rejects') != 0 or health.get('mismatch_reason') or not health.get('confidence', 0) >= .65:
        raise NavigationRefused('go2_slam_unhealthy')
    # Freshness, grid integrity and geometry, and that Go2 stands on floor its own LiDAR has cleared.
    try:
        MapGrid(source, clearance=0, require_idle_owner=False)
    except (KeyError, TypeError, ValueError) as problem:
        raise NavigationRefused(str(problem) if isinstance(problem, NavigationRefused) else 'go2_pose_unavailable')
    scans = source.get('scan_id')
    if type(scans) is not int or placement.get('scans_published') is None or scans < placement['scans_published']:
        epochs.void()
        raise NavigationRefused('go2_mapper_restarted')
    live = np.frombuffer(base64.b64decode(source['grid']['data']), dtype=np.uint8).reshape(N, N)
    c, s = math.cos(transform['yaw_rad']), math.sin(transform['yaw_rad'])
    xy = np.array([source['pose']['x'], source['pose']['y']]) @ np.array([[c, -s], [s, c]]).T + transform['translation_xy_m']
    yaw = source['pose']['yaw_rad'] + transform['yaw_rad']
    pose = {'x': float(xy[0]), 'y': float(xy[1]), 'yaw_rad': math.atan2(math.sin(yaw), math.cos(yaw))}
    owner = source.get('explorer') or {}
    idle = (owner.get('running') is False and owner.get('dry_run') is True and owner.get('state') in ('idle', 'stopped')
            and owner.get('goal') is None and owner.get('path') == [])
    # One identity for this placement of this mapper map: either changing ends every plan.
    epoch = str(uuid.uuid5(uuid.NAMESPACE_URL, epochs.current(transform, scans, source['map_epoch']) + '/' + str(source['map_epoch'])))
    args = (pose, source['age_s'], health, scans, epoch, source.get('explorer'))
    pose_xy = [pose['x'], pose['y']]
    cam_mask = camera_obstacles(pose_xy) if callable(camera_obstacles) else camera_obstacles
    return {'pose': pose, 'age_s': source['age_s'], 'map_epoch': epoch, 'blockers': [] if idle else ['go2_explorer_not_idle'],
            'live': live, 'transform': transform,
            'layers': router.layers(door_states, live, transform, pose_xy=pose_xy, camera_obstacles=cam_mask), 'args': args}


def navigation_snapshot(router, composed):
    """The map the motion path plans on. Refused unless every input a route needs is really there."""
    if composed['blockers']:
        raise NavigationRefused(composed['blockers'][0])
    return router.snapshot(composed['layers'], *composed['args'])


def check_goal(request, router):
    goal = request.get('goal_xy_m')
    if (not isinstance(goal, list) or len(goal) != 2
            or any(isinstance(v, bool) or not isinstance(v, (int, float)) or not math.isfinite(v) or abs(v) >= 16 for v in goal)):
        raise ValueError('Invalid route goal')
    if any(request.get(k) != v for k, v in router.identity.items() if k != 'model_sha256'):
        raise ValueError('Route goal is for a different scan')
    return [float(goal[0]), float(goal[1])]


OBJECT_EXCLUSION_M = .15
OBJECT_STANDOFFS_M = (.25, .30, .35, .40, .45, .50)
# Not a certainty gate: only a sanity bound on the number itself (a pin vaguer than this is not a position).
MAX_PIN_UNCERTAINTY_M = 2.


def object_viewpoints(pose, target, clearance):
    """Places to stand near a pinned object, nearest side to Go2 first.
    Tight pins (<=0.25 m, e.g. green apple) prefer 0.25–0.50 m; vaguer pins stop at clearance + uncertainty + 0.25 m."""
    unc = float(target['uncertainty_m'])
    toward = math.atan2(pose['y'] - target['xy_m'][1], pose['x'] - target['xy_m'][0])
    if unc <= .25:
        exclusion = OBJECT_EXCLUSION_M
        standoffs = OBJECT_STANDOFFS_M
    else:
        exclusion = clearance + unc
        standoffs = (exclusion + .25,)
    for standoff in standoffs:
        for turn in (0, 30, -30, 60, -60, 90, -90, 120, -120, 150, -150, 180):
            angle = toward + math.radians(turn)
            yield [target['xy_m'][0] + standoff * math.cos(angle), target['xy_m'][1] + standoff * math.sin(angle)], exclusion, standoff


def preview_route(router, epochs, placement, source, door_states, request, motion_enabled=False, max_route_m=3., target=None, legs_per_go=12, max_forward_m=1., camera_obstacles=None):
    """One read-only preview. It never creates a plan; ``motion_enabled`` only says whether Go could follow.

    target: a pinned object {object_id, label, xy_m, uncertainty_m}. The goal is then a viewpoint short of it.
    """
    goal = check_goal(request, router) if target is None else [float(v) for v in target['xy_m']]
    if target is not None and (any(request.get(k) != v for k, v in router.identity.items() if k != 'model_sha256')
                               or not math.isfinite(target['uncertainty_m']) or not 0 <= target['uncertainty_m'] <= MAX_PIN_UNCERTAINTY_M):
        raise ValueError('Object pin is for a different scan or too uncertain')
    base = {'schema': 'wendy.go2-route-preview.v1', **router.identity, 'goal_xy_m': goal, 'read_only': True,
            'motion_enabled': False, 'clearance_m': router.clearance, 'pose': None, 'pose_age_s': None, 'map_age_s': placement.get('map_age_s'),
            'pose_basis': {'source': 'lidar_wall_fit', 'surveyed': False, 'margin_m': router.pose_margin,
                           'confidence': placement.get('confidence')},
            'motion_blockers': [] if motion_enabled else ['click_navigation_not_enabled']}
    if target is not None:
        base['target'] = {'object_id': target['object_id'], 'label': target['label'], 'xy_m': list(target['xy_m']),
                          'standoff_m': OBJECT_STANDOFFS_M[0], 'keep_clear_m': OBJECT_EXCLUSION_M}
    try:
        composed = compose(router, epochs, placement, source, door_states, camera_obstacles=camera_obstacles)
    except NavigationRefused as problem:
        return refusal(base, REASONS.get(str(problem), str(problem)), placement_state=placement.get('state'))
    layers, args = composed['layers'], composed['args']
    base.update(pose=composed['pose'], pose_age_s=composed['age_s'], map_epoch=composed['map_epoch'],
                doors=[{k: d[k] for k in ('id', 'name', 'state', 'free_width_m', 'required_width_m', 'lane_clearance_m', 'passable', 'provisional') if k in d} for d in layers['door_info']])
    base['motion_blockers'] += composed['blockers']

    def door_hint(goals=None):
        """Is a door Go2 may not use between it and the goal? Then the refusal names that door and why."""
        point = target['xy_m'] if target is not None else goal
        used = [{k: d.get(k) for k in ('id', 'name', 'state', 'free_width_m', 'required_width_m', 'lane_clearance_m', 'blocked_because', 'a', 'b')}
                for d in router.doors_in_the_way(layers['door_info'], [composed['pose']['x'], composed['pose']['y']], point)]
        if not used:
            return None
        return refusal(base, used[0]['blocked_because'] if used[0]['blocked_because'] in ('doorway_too_narrow', 'doorway_obstructed') else 'route_needs_door_not_known_open',
                       blocking_doors=used)

    if target is not None:
        found, first = None, None
        for goal, exclusion, standoff in object_viewpoints(composed['pose'], target, router.clearance):
            base.update(goal_xy_m=[round(goal[0], 3), round(goal[1], 3)],
                        target={'object_id': target['object_id'], 'label': target['label'], 'xy_m': list(target['xy_m']),
                                'standoff_m': round(standoff, 2), 'keep_clear_m': round(exclusion, 2)})
            if router.goal_reason(layers, goal):
                continue
            try:
                found = router.route(router.snapshot(layers, *args), goal, keep_clear=(target['xy_m'], exclusion))
                break
            except NavigationRefused as problem:
                first = first or str(problem)
                if str(problem) in ('robot_inside_object_standoff', 'map_stale', 'localization_unhealthy', 'start_clearance_not_mapped'):
                    return refusal(base, REASONS.get(str(problem), str(problem)))
        if not found:
            return door_hint() or refusal(base, 'no_safe_object_viewpoint')
    else:
        snap_candidates = [goal]
        if router.allow_unseen_global:
            # Allow clicking slightly near a wall, furniture edge, or the edge of a 0.30 m green pixel
            # by snapping to the nearest traversable cell within 0.35 m (still strictly on Room 3 floor).
            for rad in (0.15, 0.25, 0.35):
                for deg in range(0, 360, 45):
                    a = math.radians(deg)
                    snap_candidates.append([round(goal[0] + rad * math.cos(a), 3), round(goal[1] + rad * math.sin(a), 3)])
        found = None
        first_reason = None
        for idx, cand in enumerate(snap_candidates):
            reason = router.goal_reason(layers, cand)
            if reason:
                if idx == 0:
                    first_reason = reason
                    if reason == 'goal_off_floor':
                        break
                continue
            try:
                found = router.route(router.snapshot(layers, *args), cand)
                base['goal_xy_m'] = cand
                goal = cand
                break
            except NavigationRefused as problem:
                r = REASONS.get(str(problem), str(problem))
                if idx == 0:
                    first_reason = r
                if r not in ('goal_too_close_to_obstacle', 'no_known_free_route'):
                    return refusal(base, r)
        if not found:
            reason = first_reason or 'no_known_free_route'
            return (door_hint() if reason != 'goal_off_floor' else None) or refusal(base, reason)
    path, length, grid = found
    flanks = flank_ranges(grid.explorer)
    if grid.door_crossings and (target is not None or length > .35) and flanks is not None and min(flanks) <= DOORWAY_FLANK_MIN_M:
        try:
            door_step = Navigator.door_step(grid, path[0], path)
        except NavigationRefused as problem:
            base['motion_blockers'].append(str(problem))
        else:
            if isinstance(door_step, dict):
                base['motion_blockers'].append('doorway_flank_too_close')
    if length > max_route_m:
        base['motion_blockers'].append('route_longer_than_limit')
    legs = estimated_legs(path, composed['pose']['yaw_rad'], max_forward_m)
    return {**base, 'status': 'route', 'reason': None, 'path_m': [[round(p[0], 3), round(p[1], 3)] for p in path],
            'length_m': round(length, 2), 'max_route_m': max_route_m,
            # One Go is a bounded number of legs. A longer route is walked as successive Go presses, said up front.
            'estimated_legs': legs, 'max_forward_step_m': max_forward_m, 'legs_per_go': legs_per_go, 'stages': max(1, math.ceil(legs / legs_per_go))}


def estimated_legs(path, yaw, max_forward_m=1.):
    """Roughly how many controller actions a route needs: one per turn of more than 20 degrees, one per forward
    step of up to ``max_forward_m`` along each straight, and a short step for the final stopping margin."""
    legs, heading, straight = 0, yaw, 0.
    def walked(length, last=False):
        approach = min(length, OVERSHOOT_M) if last else 0.
        return math.ceil((length - approach) / max_forward_m - 1e-9) + math.ceil(approach / LEG_M - 1e-9)
    for a, b in zip(path[::5], path[5::5]):
        new = math.atan2(b[1] - a[1], b[0] - a[0])
        if abs(math.atan2(math.sin(new - heading), math.cos(new - heading))) > math.radians(20):
            legs += walked(straight) + 1
            heading, straight = new, 0.
        straight += math.dist(a, b)
    tail = path[5 * ((len(path) - 1) // 5):]
    straight += sum(math.dist(a, b) for a, b in zip(tail, tail[1:]))
    return legs + walked(straight, last=True)


APPROACH_REASONS = ('doorway_too_narrow', 'doorway_obstructed', 'route_needs_door_not_known_open')


def doorway_approach(router, epochs, placement, source, door_states, request, blocked, facing_xy, **options):
    """The object is past a door Go2 cannot use. A route to a point on Go2's side of that door instead, from
    which it turns to face the object, or None. The result says plainly that it stops short and why."""
    doors = [d for d in (blocked or {}).get('blocking_doors') or [] if d.get('a') and d.get('b')]
    pose = (blocked or {}).get('pose')
    if (blocked or {}).get('reason') not in APPROACH_REASONS or not doors or not pose:
        return None
    here = np.array([pose['x'], pose['y']])
    # The first such door on Go2's way: the one nearest to it.
    door = min(doors, key=lambda d: math.dist(here, (np.asarray(d['a']) + np.asarray(d['b'])) / 2))
    a, b = np.asarray(door['a'], dtype=float), np.asarray(door['b'], dtype=float)
    mid, along = (a + b) / 2, (b - a) / np.linalg.norm(b - a)
    normal = np.array([-along[1], along[0]])
    if (here - mid) @ normal < 0:
        normal = -normal
    for back in (.9, 1.1, 1.3, 1.6, 2.):
        for side in (0., .3, -.3, .6, -.6):
            goal = mid + normal * back + along * side
            result = preview_route(router, epochs, placement, source, door_states,
                                   {**{k: request.get(k) for k in ('site_id', 'model_revision')}, 'goal_xy_m': [round(float(goal[0]), 3), round(float(goal[1]), 3)]}, **options)
            if result.get('status') == 'route':
                result['partial'] = {'reason': blocked['reason'], 'door': {k: door.get(k) for k in ('id', 'name', 'state', 'free_width_m', 'required_width_m')},
                                     'stops_at': 'doorway', 'distance_to_object_m': round(math.dist(result['goal_xy_m'], facing_xy), 2),
                                     'note': 'Go2 stops on its side of the door and turns to face the object; it does not reach it.'}
                return result
    return None
