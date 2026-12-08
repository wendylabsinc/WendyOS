"""Live Configuration-Space (C-Space) Walkable Ground Map fused from scan, LiDAR, and cameras.

Maintains a single persistent Walkable Ground Grid over the site where every pixel is sized for
Go2's body footprint (default 0.30 m x 0.30 m) after inflating obstacles by Go2's clearance:
  - Permanent walls / furniture come from the imported site scan.
  - Doorways are pixels on the exact same grid: open doors stay walkable (connecting rooms);
    closed or obstructed doors (from either live room-camera Qwen checks or Hesai LiDAR) seal
    those pixels so shortest-path routing cuts that path upfront.
  - Dynamic floor obstacles (people, chairs, bags, tables, etc.) detected by calibrated room
    cameras project onto the floor with a short TTL and immediately mark those pixels blocked,
    clearing as soon as the camera sees them move away.
  - Live Hesai LiDAR obstacles layer on top with highest priority and remain the sole safety
    gate for physical motion (camera data may only add caution, never declare blocked or
    unseen floor safe to step into).
"""
import base64
import math
import threading
import time
import numpy as np
from PIL import Image, ImageDraw

from navigation import BODY_CLEARANCE_M, DOOR_PRE_M, ESCAPE_CLEARANCE_M, _inflate
from site_route import N, ORIGIN, RES, cell_of

# Exported Go2-sized pixel states (uint8, x-major)
CELL_OFF_FLOOR = 0
CELL_WALKABLE_OPEN = 1      # Go2 fits comfortably (>= router.clearance, 0.55 m)
CELL_WALKABLE_TIGHT = 2     # Go2 fits through tight studio aisle (>= 0.35 m)
CELL_DOORWAY_OPEN = 3       # Passable doorway pixel connecting rooms (>= 0.25 m / measured lane)
CELL_CAMERA_BLOCKED = 4     # Blocked by live dynamic roadblock from calibrated room camera
CELL_LIDAR_BLOCKED = 5      # Blocked by live Hesai LiDAR obstacle
CELL_CLOSED_DOOR = 6        # Closed or obstructed doorway sealing the path
CELL_STATIC_BLOCKED = 7     # Permanent wall, scan obstacle, or clearance buffer

CELL_LEGEND = {
    str(CELL_OFF_FLOOR): 'off_floor',
    str(CELL_WALKABLE_OPEN): 'walkable_open',
    str(CELL_WALKABLE_TIGHT): 'walkable_tight',
    str(CELL_DOORWAY_OPEN): 'doorway_open',
    str(CELL_CAMERA_BLOCKED): 'camera_blocked',
    str(CELL_LIDAR_BLOCKED): 'lidar_blocked',
    str(CELL_CLOSED_DOOR): 'closed_door',
    str(CELL_STATIC_BLOCKED): 'static_blocked',
}

# Physical floor obstacle classes detected by YOLO11n on calibrated room cameras.
# Small target objects (apples, balls, color regions) are intentionally excluded so Go2 can
# still approach pinned targets without the target itself becoming a roadblock.
OBSTACLE_CLASSES = frozenset({
    'person', 'chair', 'couch', 'sofa', 'dining table', 'table', 'bench',
    'suitcase', 'backpack', 'bicycle', 'motorcycle', 'potted plant', 'bed',
    'dog', 'refrigerator', 'oven', 'skateboard',
})

DEFAULT_TTL_S = 20.0
DEFAULT_DOOR_TTL_S = 90.0
DEFAULT_SELF_EXCLUDE_M = 0.55
DEFAULT_MIN_CONFIDENCE = 0.35
DEFAULT_CELL_M = 0.30
CLOSE_LIDAR_DOOR_M = 2.5


def _floor_bounds(floor_mask, stride):
    """Compact scan-grid bounding box covering the site floor, aligned to ``stride``."""
    xs, ys = np.where(floor_mask)
    if not len(xs):
        return 0, N, 0, N
    pad = stride
    ix0 = max(0, (int(xs.min()) - pad) // stride * stride)
    iy0 = max(0, (int(ys.min()) - pad) // stride * stride)
    ix1 = min(N, int(math.ceil((int(xs.max()) + 1 + pad) / stride)) * stride)
    iy1 = min(N, int(math.ceil((int(ys.max()) + 1 + pad) / stride)) * stride)
    return ix0, max(ix0 + stride, ix1), iy0, max(iy0 + stride, iy1)


def _rasterize_circles(items):
    """Rasterize floor roadblock discs onto the (N, N) 0.10 m scan grid."""
    mask = np.zeros((N, N), dtype=bool)
    for item in items:
        x, y = item['xy_m']
        r = float(item['radius_m'])
        cx, cy = cell_of([x, y])
        rad = max(1, int(math.ceil(r / RES)))
        x0, x1 = max(0, cx - rad), min(N, cx + rad + 1)
        y0, y1 = max(0, cy - rad), min(N, cy + rad + 1)
        if x0 >= x1 or y0 >= y1:
            continue
        gx = ORIGIN + (np.arange(x0, x1) + 0.5) * RES
        gy = ORIGIN + (np.arange(y0, y1) + 0.5) * RES
        dist2 = (gx[:, None] - x) ** 2 + (gy[None, :] - y) ** 2
        mask[x0:x1, y0:y1] |= dist2 <= (r + 1e-6) ** 2
    return mask


def _near_floor(floor_mask, xy, margin_cells=2):
    """True if ``xy`` lands on or within ``margin_cells`` of the site's floor polygon."""
    cx, cy = cell_of(xy)
    if not (0 <= cx < N and 0 <= cy < N):
        return False
    x0, x1 = max(0, cx - margin_cells), min(N, cx + margin_cells + 1)
    y0, y1 = max(0, cy - margin_cells), min(N, cy + margin_cells + 1)
    return bool(np.any(floor_mask[x0:x1, y0:y1]))


class WalkableMap:
    """Fuses static site geometry, live room-camera roadblocks, camera/LiDAR doors, and live LiDAR."""

    def __init__(self, router, ttl_s=DEFAULT_TTL_S, self_exclude_m=DEFAULT_SELF_EXCLUDE_M,
                 min_confidence=DEFAULT_MIN_CONFIDENCE, cell_m=DEFAULT_CELL_M, clock=time.time):
        self.router = router
        self.ttl_s = float(ttl_s)
        self.self_exclude_m = float(self_exclude_m)
        self.min_confidence = float(min_confidence)
        self.stride = max(1, int(round(float(cell_m) / RES)))
        self.cell_m = round(self.stride * RES, 3)
        self.clock = clock
        self.lock = threading.Lock()
        self._camera_obs = {}   # camera_id -> {'updated_at': float, 'expires_at': float, 'items': list}
        self.ix0, self.ix1, self.iy0, self.iy1 = _floor_bounds(router.floor, self.stride)
        self.gw = (self.ix1 - self.ix0) // self.stride
        self.gh = (self.iy1 - self.iy0) // self.stride

    def ingest_camera(self, camera_id, pose, objects, now=None):
        """Project current obstacle detections from one calibrated camera onto the site floor.

        Replaces that camera's previous dynamic roadblocks immediately so moving obstacles clear
        on the next frame rather than lingering until TTL expiry.
        """
        if getattr(pose, 'frame', None) != 'site' or not hasattr(pose, 'floor'):
            return 0
        # Loosely calibrated cameras (>25 px normalized RMS at 640px width) can project floor points
        # >0.5 m off and drop phantom roadblocks across narrow doorways; still usable for VLM checks.
        sigma = getattr(pose, 'pixel_sigma', None)
        scale = getattr(pose, 'pixel_scale', 1.0) or 1.0
        if isinstance(sigma, (int, float)) and not isinstance(sigma, bool) and (sigma / scale) > 25.0:
            self.clear_camera(camera_id)
            return 0
        ts = float(self.clock() if now is None else now)
        w, h = pose.size
        items = []
        for idx, obj in enumerate(objects or ()):
            label = str(obj.get('label') or '').strip().lower()
            if label not in OBSTACLE_CLASSES:
                continue
            conf = obj.get('confidence')
            if conf is not None:
                try:
                    conf = float(conf)
                except (TypeError, ValueError):
                    continue
                if conf < self.min_confidence:
                    continue
            else:
                conf = 1.0
            box = obj.get('box')
            if not isinstance(box, (list, tuple)) or len(box) != 4:
                continue
            left, top, right, bottom = (float(v) for v in box)
            if not (0.0 <= left < right <= 1.0 and 0.0 <= top < bottom <= 1.0):
                continue
            v_bottom = bottom * h
            if v_bottom > h - 2.0:
                continue
            u_center = (left + right) * w * 0.5
            hit = pose.floor((u_center, v_bottom))
            if not hit:
                continue
            xy, ground_dist, depression = hit
            if ground_dist > pose.max_range or depression < pose.min_depression:
                continue
            if hasattr(pose, 'behind_wall') and pose.behind_wall(xy):
                continue
            if not _near_floor(self.router.floor, xy):
                continue
            mpp = math.hypot(ground_dist, pose.height) / pose.focal
            width_m = (right - left) * w * mpp
            height_m = (bottom - top) * h * mpp
            if not (0.15 <= width_m <= 2.5 and 0.20 <= height_m <= 3.0):
                continue
            radius_m = round(min(0.55, max(0.20, width_m * 0.42)), 2)
            items.append({
                'id': f'{camera_id}:{obj.get("id", idx)}',
                'camera_id': camera_id,
                'label': label,
                'confidence': round(conf, 2),
                'xy_m': [round(float(xy[0]), 3), round(float(xy[1]), 3)],
                'radius_m': radius_m,
                'width_m': round(width_m, 2),
                'height_m': round(height_m, 2),
                'distance_m': round(ground_dist, 2),
                'observed_at': ts,
            })
        with self.lock:
            self._camera_obs[camera_id] = {
                'updated_at': ts,
                'expires_at': ts + self.ttl_s,
                'items': items,
            }
        return len(items)

    def clear_camera(self, camera_id=None):
        """Forget dynamic obstacles for one camera (or all cameras if ``camera_id`` is None)."""
        with self.lock:
            if camera_id is None:
                self._camera_obs.clear()
            else:
                self._camera_obs.pop(camera_id, None)

    def active_roadblocks(self, pose_xy=None, now=None):
        """Currently active camera roadblocks, pruned for TTL, Go2 self-exclusion, and cross-camera overlap."""
        ts = float(self.clock() if now is None else now)
        raw = []
        with self.lock:
            expired = [cid for cid, entry in self._camera_obs.items() if ts > entry['expires_at']]
            for cid in expired:
                self._camera_obs.pop(cid, None)
            for entry in self._camera_obs.values():
                for item in entry['items']:
                    raw.append({**item, 'age_s': round(max(0.0, ts - item['observed_at']), 1)})
        # Exclude detections sitting directly on top of Go2 itself (e.g. camera seeing Go2 as a dog/chair).
        if pose_xy is not None:
            px, py = float(pose_xy[0]), float(pose_xy[1])
            raw = [item for item in raw if math.hypot(item['xy_m'][0] - px, item['xy_m'][1] - py) > self.self_exclude_m]
        # Deduplicate overlapping detections from multiple cameras (keep nearer / higher-confidence view).
        raw.sort(key=lambda it: (it['distance_m'], -it['confidence']))
        merged = []
        for item in raw:
            dup = False
            for kept in merged:
                if kept['camera_id'] != item['camera_id'] and math.dist(kept['xy_m'], item['xy_m']) <= 0.45:
                    kept['radius_m'] = max(kept['radius_m'], item['radius_m'])
                    dup = True
                    break
            if not dup:
                merged.append(dict(item))
        return merged

    def camera_obstacle_mask(self, pose_xy=None, now=None):
        """(N, N) boolean mask of active camera roadblocks on the 0.10 m scan grid."""
        items = self.active_roadblocks(pose_xy=pose_xy, now=now)
        if not items:
            return np.zeros((N, N), dtype=bool)
        return _rasterize_circles(items)

    @staticmethod
    def fuse_doors(doors, camera_evidence=None, pose_xy=None, now=None, door_ttl_s=DEFAULT_DOOR_TTL_S):
        """Fuse LiDAR door states with fresh room-camera Qwen VLM door states.

        Rules:
          - If Go2 is standing right at a door (<= 1.5 m) and LiDAR clearly reports open/closed,
            close-range LiDAR takes precedence.
          - While Go2 is localized, a LiDAR open observation takes precedence over a
            distant camera reporting 'closed'.
          - Otherwise, either sensor reporting 'closed' seals the doorway upfront.
          - If neither reports 'closed', either reporting 'open' marks the doorway 'open' (and
            SiteRouter still treats LiDAR-unmeasured camera-open doors as provisional until LiDAR
            measures the physical opening on arrival).
        """
        ts = float(time.time() if now is None else now)
        evidence = camera_evidence or {}
        fused = []
        for door in doors or ():
            did = str(door.get('id'))
            lidar_state = door.get('state', 'unknown')
            if lidar_state not in ('open', 'closed', 'unknown'):
                lidar_state = 'unknown'
            cam = evidence.get(did)
            cam_state = 'unknown'
            cam_reason = None
            if isinstance(cam, dict):
                received = cam.get('source_received_at')
                if isinstance(received, (int, float)) and 0.0 <= ts - float(received) <= door_ttl_s:
                    if cam.get('state') in ('open', 'closed', 'unknown'):
                        cam_state = cam['state']
                        cam_reason = cam.get('reason')
            close_lidar = False
            if pose_xy is not None and 'a' in door and 'b' in door and lidar_state in ('open', 'closed'):
                mid = [(door['a'][0] + door['b'][0]) * 0.5, (door['a'][1] + door['b'][1]) * 0.5]
                if math.dist(pose_xy, mid) <= CLOSE_LIDAR_DOOR_M:
                    close_lidar = True
            if close_lidar:
                state = lidar_state
                source = 'camera+lidar' if cam_state == lidar_state else 'lidar'
            elif lidar_state == 'open' and pose_xy is not None:
                # Live LiDAR rays/trajectory already proved this opening is physically open;
                # never let a distant camera check (e.g. glass doorway reflection) falsely seal it.
                state = 'open'
                source = 'camera+lidar' if cam_state == 'open' else 'lidar'
            elif lidar_state == 'closed' or cam_state == 'closed':
                state = 'closed'
                source = 'camera+lidar' if (lidar_state == 'closed' and cam_state == 'closed') else ('lidar' if lidar_state == 'closed' else 'camera')
            elif lidar_state == 'open' or cam_state == 'open':
                state = 'open'
                source = 'lidar' if lidar_state == 'open' else 'camera'
            else:
                state = 'unknown'
                source = 'unknown'
            row = dict(door)
            row['state'] = state
            row['lidar_state'] = lidar_state
            row['camera_state'] = cam_state
            row['door_source'] = source
            if cam_reason:
                row['camera_reason'] = cam_reason
            fused.append(row)
        return fused

    def _cspace_masks(self, layers):
        """Compute Go2 C-space walkable & attribution masks on the 0.10 m scan grid, matching MapGrid."""
        floor = layers['floor']
        scan_blocked = layers['scan_blocked']
        lidar = layers['lidar']
        camera = layers.get('camera')
        if camera is None:
            camera = np.zeros((N, N), dtype=bool)
        clearance = self.router.clearance

        # Doorway throat mask & measured crossing lanes (matches navigation.MapGrid)
        doorway_mask = np.zeros((N, N), dtype=bool)
        passable_doors = layers.get('passable_doors') or []
        if passable_doors:
            dimg = Image.new('L', (N, N))
            ddraw = ImageDraw.Draw(dimg)
            for seg in passable_doors:
                if isinstance(seg, list) and len(seg) == 2:
                    pts = [((p[0] - ORIGIN) / RES, (p[1] - ORIGIN) / RES) for p in seg]
                    ddraw.line(pts, fill=255, width=13)
            doorway_mask = np.asarray(dimg).T > 0

        lane_mask = np.zeros((N, N), dtype=bool)
        crossings = layers.get('door_crossings') or []
        if crossings:
            limg = Image.new('L', (N, N))
            ldraw = ImageDraw.Draw(limg)
            reach = DOOR_PRE_M + 0.2
            for door in crossings:
                try:
                    c = [float(v) for v in door['centre_xy_m']]
                    nrm = [float(v) for v in door['normal']]
                    width = float(door['width_m'])
                except (KeyError, TypeError, ValueError):
                    continue
                if len(c) != 2 or len(nrm) != 2 or not all(map(math.isfinite, [*c, *nrm, width])):
                    continue
                if abs(math.hypot(*nrm) - 1.0) > 0.01 or not 0.5 <= width <= 3.0:
                    continue
                pts = [((c[0] + k * reach * nrm[0] - ORIGIN) / RES, (c[1] + k * reach * nrm[1] - ORIGIN) / RES) for k in (-1, 1)]
                ldraw.line(pts, fill=255, width=5)
            lane_mask = np.asarray(limg).T > 0

        def walkable_for(raw_blocked):
            open_blk = _inflate(raw_blocked, clearance, RES)
            if self.router.allow_unseen_global:
                aisle_blk = _inflate(raw_blocked, min(clearance, ESCAPE_CLEARANCE_M), RES)
                door_blk = _inflate(raw_blocked, min(clearance, BODY_CLEARANCE_M), RES)
                tight_blk = np.where(doorway_mask, door_blk, aisle_blk) if np.any(doorway_mask) else aisle_blk
                if np.any(lane_mask):
                    tight_blk = tight_blk & ~(lane_mask & ~raw_blocked)
            else:
                tight_blk = open_blk
            return (~open_blk) & floor, (~tight_blk) & floor

        static_raw = scan_blocked | ~floor
        _, walk_static = walkable_for(static_raw)
        _, walk_plus_lidar = walkable_for(static_raw | lidar)
        open_all, walk_all = walkable_for(static_raw | lidar | camera)

        # Closed/blocked doorway bands so the map explicitly highlights sealed doors
        closed_door_mask = np.zeros((N, N), dtype=bool)
        for info in layers.get('door_info') or ():
            if not info.get('passable') and 'a' in info and 'b' in info:
                closed_door_mask |= self.router.door_band(info, width_cells=5)

        # Raw obstacle footprints on floor + cells newly cut from walkable space by camera roadblocks.
        # Keeping LiDAR attribution to actual LiDAR hits avoids painting giant red clearance halos
        # around every room wall while still leaving those clearance pixels non-walkable.
        lidar_impact = lidar & floor
        camera_impact = (camera & floor) | (walk_plus_lidar & ~walk_all)
        doorway_walkable = walk_all & (doorway_mask | lane_mask)
        return {
            'floor': floor,
            'open_walkable': open_all,
            'tight_walkable': walk_all & ~open_all,
            'doorway_walkable': doorway_walkable,
            'camera_blocked': camera_impact,
            'lidar_blocked': lidar_impact,
            'closed_door': closed_door_mask & floor,
        }

    def snapshot(self, doors, live=None, transform=None, pose_xy=None, camera_evidence=None, now=None):
        """Build the compact Go2-sized Walkable Ground Pixel Grid JSON snapshot."""
        ts = float(self.clock() if now is None else now)
        fused_doors = self.fuse_doors(doors, camera_evidence=camera_evidence, pose_xy=pose_xy, now=ts)
        roadblocks = self.active_roadblocks(pose_xy=pose_xy, now=ts)
        cam_mask = _rasterize_circles(roadblocks) if roadblocks else np.zeros((N, N), dtype=bool)
        go2_placed = live is not None and transform is not None
        live_grid = live if go2_placed else np.zeros((N, N), dtype=np.uint8)
        tf = transform if go2_placed else {'yaw_rad': 0.0, 'translation_xy_m': [0.0, 0.0]}
        layers = self.router.layers(fused_doors, live_grid, tf, pose_xy=pose_xy, camera_obstacles=cam_mask)
        masks = self._cspace_masks(layers)

        s = self.stride
        x0, x1, y0, y1 = self.ix0, self.ix1, self.iy0, self.iy1

        def block_any(arr):
            sub = arr[x0:x1, y0:y1]
            return sub.reshape(self.gw, s, self.gh, s).any(axis=(1, 3))

        def block_center(arr):
            sub = arr[x0:x1, y0:y1]
            mid = s // 2
            return sub.reshape(self.gw, s, self.gh, s)[:, mid, :, mid]

        has_floor = block_any(masks['floor'])
        has_closed_door = block_any(masks['closed_door'])
        has_lidar = block_any(masks['lidar_blocked'])
        has_camera = block_any(masks['camera_blocked'])
        has_door_walk = block_any(masks['doorway_walkable'])
        has_open_walk = block_center(masks['open_walkable'])
        has_tight_walk = block_center(masks['tight_walkable'])
        has_walk = has_open_walk | has_tight_walk | has_door_walk

        # Every walkable pixel guarantees Go2 fits there (computed after full C-space inflation).
        # Blocked pixels show why a non-walkable pixel is blocked (closed door, LiDAR hit, or camera roadblock).
        grid = np.full((self.gw, self.gh), CELL_OFF_FLOOR, dtype=np.uint8)
        grid[has_floor] = CELL_STATIC_BLOCKED
        grid[has_camera & ~has_walk] = CELL_CAMERA_BLOCKED
        grid[has_lidar & ~has_walk] = CELL_LIDAR_BLOCKED
        grid[has_tight_walk] = CELL_WALKABLE_TIGHT
        grid[has_open_walk] = CELL_WALKABLE_OPEN
        grid[has_door_walk] = CELL_DOORWAY_OPEN
        grid[has_closed_door] = CELL_CLOSED_DOOR

        cell_area = self.cell_m * self.cell_m
        walkable_mask = (grid == CELL_WALKABLE_OPEN) | (grid == CELL_WALKABLE_TIGHT) | (grid == CELL_DOORWAY_OPEN)
        by_id = {str(d.get('id')): d for d in fused_doors}
        doors_summary = []
        for info in layers.get('door_info') or ():
            src = by_id.get(str(info.get('id')), {})
            doors_summary.append({
                **{k: info[k] for k in ('id', 'name', 'state', 'free_width_m', 'required_width_m',
                                        'lane_clearance_m', 'passable', 'blocked_because', 'provisional', 'a', 'b')
                   if k in info},
                'lidar_state': src.get('lidar_state', 'unknown'),
                'camera_state': src.get('camera_state', 'unknown'),
                'door_source': src.get('door_source', 'unknown'),
                **({'camera_reason': src['camera_reason']} if src.get('camera_reason') else {}),
            })

        return {
            'schema': 'wendy.walkable-map.v1',
            **self.router.identity,
            'generated_at': round(ts, 2),
            'go2_placed': go2_placed,
            'pose_xy_m': [round(float(pose_xy[0]), 3), round(float(pose_xy[1]), 3)] if pose_xy is not None else None,
            'grid': {
                'cell_m': self.cell_m,
                'origin_xy_m': [round(ORIGIN + x0 * RES, 3), round(ORIGIN + y0 * RES, 3)],
                'width': self.gw,
                'height': self.gh,
                'encoding': 'base64-uint8-x-major',
                'data': base64.b64encode(grid.tobytes()).decode(),
                'legend': CELL_LEGEND,
            },
            'stats': {
                'walkable_pixels': int(walkable_mask.sum()),
                'walkable_m2': round(int(walkable_mask.sum()) * cell_area, 1),
                'open_pixels': int((grid == CELL_WALKABLE_OPEN).sum()),
                'tight_pixels': int((grid == CELL_WALKABLE_TIGHT).sum()),
                'doorway_pixels': int((grid == CELL_DOORWAY_OPEN).sum()),
                'camera_blocked_pixels': int((grid == CELL_CAMERA_BLOCKED).sum()),
                'lidar_blocked_pixels': int((grid == CELL_LIDAR_BLOCKED).sum()),
                'closed_door_pixels': int((grid == CELL_CLOSED_DOOR).sum()),
                'active_roadblocks': len(roadblocks),
            },
            'roadblocks': roadblocks,
            'doors': doors_summary,
        }
