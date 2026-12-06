"""Map/sensor-only coverage and ground planning. No simulator imports or labels."""
import heapq
import math
import numpy as np


def coverage(blueprint, calibration, home, altitude=1.8):
    # Cover the admitted map, overlapping the footprint at a 0.6 m object top.
    # Height/overlap are sensor mission parameters, never target coordinates.
    fx, fy, _, _ = calibration['intrinsics_fx_fy_cx_cy']
    span = np.array([calibration['width']/fx, calibration['height']/fy])*(altitude-.6)*.72
    axes = []
    for i, key in enumerate(('x', 'y')):
        lo, hi = blueprint['bounds'][key]
        count = max(1, math.ceil((hi-lo)/span[i]))
        axes.append(np.linspace(lo+(hi-lo)/count/2, hi-(hi-lo)/count/2, count))
    xs, ys = axes
    if abs(home[1]-ys[-1]) < abs(home[1]-ys[0]):
        ys = ys[::-1]
    if abs(home[0]-xs[-1]) < abs(home[0]-xs[0]):
        xs = xs[::-1]
    return [[float(x), float(y), altitude] for row, y in enumerate(ys) for x in (xs if row % 2 == 0 else xs[::-1])]


def scan_points(scan, pose):
    ranges = np.asarray([np.nan if v is None else v for v in scan['ranges_m']])
    angles = np.asarray(scan['angles_rad'])
    good = np.isfinite(ranges) & (ranges > .15) & (ranges < scan['max_range_m'])
    local = np.c_[ranges[good]*np.cos(angles[good]), ranges[good]*np.sin(angles[good])]
    local += np.asarray(scan['sensor_offset_body_m'])[:2]
    c, s = math.cos(pose[2]), math.sin(pose[2])
    return local @ np.array([[c, s], [-s, c]])+pose[:2]


class GroundPlanner:
    def __init__(self, blueprint, resolution=.16, clearance=.38):
        self.blueprint, self.resolution, self.clearance = blueprint, resolution, clearance
        self.axes = [np.arange(*[blueprint['bounds'][key][0], blueprint['bounds'][key][1]+resolution/2], resolution) for key in ('x', 'y')]
        self.points = np.stack(np.meshgrid(*self.axes, indexing='ij'), axis=-1)
        self.static = np.zeros(self.points.shape[:2], dtype=bool)
        for box in blueprint.get('objects', []):
            c, s = math.cos(box.get('yaw', 0.)), math.sin(box.get('yaw', 0.))
            local = (self.points-np.asarray(box['position'][:2])) @ np.array([[c,-s],[s,c]])
            self.static |= np.all(np.abs(local) < np.asarray(box['half_size'][:2])+clearance, axis=-1)

    def route(self, start, target, scan, pose, standoff=1.05, *, dynamic_obstacles=()):
        blocked = self.static.copy()
        for point in scan_points(scan, pose):
            blocked |= np.sum((self.points-point)**2, axis=-1) < self.clearance**2
        # Peer estimates cover low objects, such as landed drones, that the
        # horizontal LiDAR plane cannot see. These remain separate observations.
        for obstacle in dynamic_obstacles:
            center = np.asarray(obstacle['position_m'], dtype=float)
            radius = obstacle['radius_m']
            if (center.shape != (2,) or not np.isfinite(center).all()
                    or isinstance(radius, bool) or not isinstance(radius, (int, float))
                    or not math.isfinite(radius) or not 0 < radius <= 3):
                raise ValueError('invalid dynamic obstacle estimate')
            blocked |= np.sum((self.points-center)**2, axis=-1) < radius**2
        index = tuple(int(np.argmin(abs(axis-start[i]))) for i, axis in enumerate(self.axes))
        # The current occupied footprint can be exited, but never tunnel through a wall.
        blocked[index] = False
        distance = np.linalg.norm(self.points-target, axis=-1)
        goals = (~blocked) & (distance >= standoff) & (distance < standoff+self.resolution*1.6)
        candidates = np.argwhere(goals)
        if not len(candidates):
            raise ValueError('no free inspection viewpoint supported by map and LiDAR')
        frontier, cost, parent = [(0., index)], {index:0.}, {}
        end = None
        while frontier:
            _, current = heapq.heappop(frontier)
            if goals[current]:
                end = current
                break
            for dx, dy in ((1,0),(-1,0),(0,1),(0,-1),(1,1),(1,-1),(-1,1),(-1,-1)):
                nxt = current[0]+dx, current[1]+dy
                if not (0 <= nxt[0] < blocked.shape[0] and 0 <= nxt[1] < blocked.shape[1]) or blocked[nxt]:
                    continue
                if dx and dy and (blocked[current[0]+dx,current[1]] or blocked[current[0],current[1]+dy]):
                    continue
                new = cost[current]+math.hypot(dx,dy)
                if new < cost.get(nxt, math.inf):
                    cost[nxt], parent[nxt] = new, current
                    heuristic = max(0., np.linalg.norm(self.points[nxt]-target)-standoff)/self.resolution
                    heapq.heappush(frontier, (new+heuristic,nxt))
        if end is None:
            raise ValueError('no collision-free inspection route supported by map and LiDAR')
        route = [self.points[end].tolist()]
        while end in parent:
            end = parent[end]
            route.append(self.points[end].tolist())
        return list(reversed(route))
