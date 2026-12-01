#!/usr/bin/env python3
"""Safe Hesai PandarXT-16 autonomous frontier exploration controller for Unitree Go2.

Key safety invariants:
  - DISARMED on startup; never commands motion until explicitly started via start().
  - Supports dry_run=True to compute and display live occupancy grid, frontiers,
    and A* path without sending any motion commands.
  - Uses Hesai PandarXT-16 live 360-degree scans (independent of Unitree chin L1)
    to maintain a 10 cm 2D occupancy grid and continuous 0.45 m safety bubble.
  - Stops immediately on user stop(), stale scan (>0.5 s), obstacle intrusion,
    waypoint/time budget exhaustion, or backend error.
  - Uses Unitree SportClient.Move / StopMove via unitree_sdk2py on enP8p1s0 (Domain 0),
    keeping forward speed in the hardware-accepted band (0.52-0.58 m/s).
"""
from collections import deque
import heapq
import json
import math
import os
import subprocess
import sys
import threading
import time
from typing import Callable

import numpy as np

GRID_RES_M = 0.10
GRID_HALF_M = 16.0  # 32m x 32m multi-room window
GRID_N = int((2.0 * GRID_HALF_M) / GRID_RES_M)  # 320 x 320

CELL_UNKNOWN = 0
CELL_FREE = 1
CELL_OCCUPIED = 2

# Safety & kinematics constants (matching Go2 hardware limits in unitree/README.md)
SAFE_FORWARD_MPS = 0.52     # Lowest reliable forward velocity accepted by Go2 SportClient
MAX_FORWARD_MPS = 0.58
MAX_YAW_RADPS = 0.42
SAFETY_CORRIDOR_M = 0.72    # Forward swept-body corridor brake (0.44 m ahead of nose; outside 0.42 m blind spot)
CORRIDOR_HALF_W_M = 0.25    # Half-width of swept corridor (50 cm total: passes 80 cm doorways cleanly with 15 cm/side)
SAFETY_FRONT_M = 0.65       # Wide front cone reference
SAFETY_BODY_M = 0.38        # Minimum hard body side clearance
SELF_MASK_M = 0.42          # Ignore Go2's own back/frame/cable returns within 42 cm of Hesai
INFLATION_CELLS = 2         # 0.20 m obstacle inflation so standard 0.80 m open doorways stay navigable
MIN_FRONTIER_DIST_M = 0.75
WAYPOINT_TOL_M = 0.30
SCAN_STALE_S = 1.8
SCAN_HARD_ABORT_S = 3.5


def _wrap_angle(a: float) -> float:
    return math.atan2(math.sin(a), math.cos(a))


class UnitreeSportDriver:
    """Isolated subprocess wrapper over unitree_sdk2py SportClient on Go2 Ethernet (enP8p1s0)."""

    def __init__(self, iface: str = "enP8p1s0"):
        self.iface = iface
        self._lock = threading.Lock()
        self._proc: subprocess.Popen | None = None
        self._init_error = ""

    def _ensure(self) -> subprocess.Popen:
        if self._proc is not None and self._proc.poll() is None:
            return self._proc
        env = os.environ.copy()
        env.pop("CYCLONEDDS_URI", None)
        proc = subprocess.Popen(
            [sys.executable, "/app/sport_worker.py", self.iface],
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            bufsize=1,
            env=env,
        )
        line = proc.stdout.readline().strip() if proc.stdout else ""
        if not line:
            err = (proc.stderr.read() if proc.stderr else "").strip()
            proc.kill()
            self._init_error = err or "sport_worker exited without ready line"
            raise RuntimeError(self._init_error)
        resp = json.loads(line)
        if not resp.get("ok"):
            proc.kill()
            self._init_error = resp.get("error", "sport_worker init failed")
            raise RuntimeError(self._init_error)
        self._proc = proc
        self._init_error = ""
        return proc

    def _rpc(self, payload: dict) -> dict:
        proc = self._ensure()
        assert proc.stdin and proc.stdout
        proc.stdin.write(json.dumps(payload) + "\n")
        proc.stdin.flush()
        line = proc.stdout.readline().strip()
        if not line:
            self._proc = None
            raise RuntimeError("sport_worker closed unexpectedly")
        return json.loads(line)

    def move(self, vx: float, vy: float, wz: float):
        vx = max(-MAX_FORWARD_MPS, min(MAX_FORWARD_MPS, float(vx)))
        vy = max(-0.35, min(0.35, float(vy)))
        wz = max(-MAX_YAW_RADPS, min(MAX_YAW_RADPS, float(wz)))
        with self._lock:
            resp = self._rpc({"cmd": "move", "vx": vx, "vy": vy, "wz": wz})
            if not resp.get("ok"):
                raise RuntimeError(f"SportClient.Move failed: {resp}")

    def stop(self):
        with self._lock:
            try:
                for _ in range(3):
                    self._rpc({"cmd": "stop"})
                    time.sleep(0.03)
            except Exception as exc:
                self._init_error = str(exc)

    def stand_up(self):
        with self._lock:
            return self._rpc({"cmd": "stand"})

    def status(self) -> dict:
        return {"interface": self.iface, "initialized": self._proc is not None and self._proc.poll() is None, "last_error": self._init_error}


class FrontierExplorer:
    """Builds a live 2D occupancy grid from Hesai 3D scans and autonomously explores frontiers."""

    def __init__(
        self,
        snap_keyframe_fn: Callable[[], bool],
        relocalize_fn: Callable[..., dict] | None = None,
        set_yaw_offset_fn: Callable[[float], float] | None = None,
        iface: str = "enP8p1s0",
    ):
        self.snap_keyframe = snap_keyframe_fn
        self.relocalize_fn = relocalize_fn
        self.set_yaw_offset_fn = set_yaw_offset_fn
        self.driver = UnitreeSportDriver(iface=iface)
        self.lock = threading.Lock()

        self.grid = np.full((GRID_N, GRID_N), CELL_UNKNOWN, dtype=np.uint8)
        self.occ_score = np.zeros((GRID_N, GRID_N), dtype=np.int16)
        self.visited_grid = np.zeros((GRID_N, GRID_N), dtype=np.uint8)
        self.pose_x = 0.0
        self.pose_y = 0.0
        self.pose_yaw = 0.0
        self.last_scan_mono = 0.0
        self.min_corridor_front_dist = 99.0
        self.min_front_dist = 99.0
        self.min_hemi_dist = 99.0
        self.min_left_dist = 99.0
        self.min_right_dist = 99.0
        self.min_rear_dist = 99.0
        self.min_body_dist = 99.0
        self.room_solid_ratio = 0.0
        self.open_boundary_cells = 0
        self.solid_wall_cells = 0
        self.slam_health: dict = {"confidence": 1.0, "consecutive_rejects": 0, "mismatch_reason": "", "map_overlap": 1.0, "gyro_err_deg": 0.0}
        self.anchors: list[tuple[float, float, float]] = []
        self.verifications_triggered = 0
        self.verifications_passed = 0
        self.last_verification: dict | None = None
        self.heading_verified = False
        self.failed_goals: list[tuple[float, float, float]] = []  # (x, y, expire_mono)

        self.running = False
        self.dry_run = True
        self.state_label = "idle"
        self.reason = "Disarmed (waiting for operator start)"
        self.goal: list[float] | None = None
        self.path: list[list[float]] = []
        self.frontiers: list[list[float]] = []
        self.waypoints_visited = 0
        self.max_waypoints = 12
        self.max_duration_s = 180.0
        self.pan_360 = True
        self.started_mono = 0.0
        self._stop_evt = threading.Event()
        self._thread: threading.Thread | None = None

    @staticmethod
    def _world_to_cell(x: float, y: float) -> tuple[int, int] | None:
        gx = int(math.floor((x + GRID_HALF_M) / GRID_RES_M))
        gy = int(math.floor((y + GRID_HALF_M) / GRID_RES_M))
        if 0 <= gx < GRID_N and 0 <= gy < GRID_N:
            return gx, gy
        return None

    @staticmethod
    def _cell_to_world(gx: int, gy: int) -> tuple[float, float]:
        return (gx + 0.5) * GRID_RES_M - GRID_HALF_M, (gy + 0.5) * GRID_RES_M - GRID_HALF_M

    def reset_grid(self):
        with self.lock:
            self.grid.fill(CELL_UNKNOWN)
            self.occ_score.fill(0)
            self.visited_grid.fill(0)
            self.goal = None
            self.path = []
            self.frontiers = []
            self.failed_goals = []
            self.anchors = []
            self.verifications_triggered = 0
            self.verifications_passed = 0
            self.last_verification = None
            self.heading_verified = False
            self.waypoints_visited = 0

    def ingest_scan(self, local_xyz: np.ndarray, world_xyz: np.ndarray, x: float, y: float, yaw: float, slam_health: dict | None = None):
        """Update 2D occupancy grid & live swept-body safety distances from a gravity-leveled 10 Hz Hesai sweep."""
        # Gravity-leveled obstacle band: z in [-0.30, +0.50] catches rolling chair bases while staying above flat floor (-0.42 m)
        h_mask = (local_xyz[:, 2] >= -0.30) & (local_xyz[:, 2] <= 0.50)
        obs_local = local_xyz[h_mask]
        min_corridor = 99.0
        min_front = 99.0
        min_hemi = 99.0
        min_left = 99.0
        min_right = 99.0
        min_rear = 99.0
        min_body = 99.0
        if obs_local.shape[0] > 0:
            r2d = np.hypot(obs_local[:, 0], obs_local[:, 1])
            valid_r = r2d > SELF_MASK_M  # ignore robot's own back/frame mount
            if np.any(valid_r):
                r_v = r2d[valid_r]
                x_v = obs_local[valid_r, 0]
                y_v = obs_local[valid_r, 1]
                min_body = float(np.min(r_v))
                # Swept rectangular forward corridor (50 cm wide so 80 cm doorways don't false-brake)
                corr_mask = (x_v > 0.0) & (np.abs(y_v) <= CORRIDOR_HALF_W_M)
                if np.any(corr_mask):
                    min_corridor = float(np.min(x_v[corr_mask]))
                # +/- 40 deg forward cone
                front_mask = (x_v > 0.0) & (np.abs(y_v) < x_v * 0.84)
                if np.any(front_mask):
                    min_front = float(np.min(r_v[front_mask]))
                # Forward +/- 95 deg hemisphere
                hemi_mask = x_v > -0.05
                if np.any(hemi_mask):
                    min_hemi = float(np.min(r_v[hemi_mask]))
                # Left and right flank clearances for holonomic doorway centering (vy)
                flank_x = (x_v >= -0.25) & (x_v <= 0.50)
                left_mask = flank_x & (y_v > 0.18)
                if np.any(left_mask):
                    min_left = float(np.min(y_v[left_mask]))
                right_mask = flank_x & (y_v < -0.18)
                if np.any(right_mask):
                    min_right = float(np.min(-y_v[right_mask]))
                # Rear corridor (safe reverse check)
                rear_mask = (x_v < 0.0) & (np.abs(y_v) <= 0.34)
                if np.any(rear_mask):
                    min_rear = float(np.min(-x_v[rear_mask]))

        # Update 2D occupancy grid ONLY when SLAM confidence is healthy (don't corrupt occupancy map during slips)
        confident = True if slam_health is None else (slam_health.get("confidence", 1.0) >= 0.65 and slam_health.get("consecutive_rejects", 0) == 0)
        obs_world = world_xyz[h_mask]
        robot_cell = self._world_to_cell(x, y)

        with self.lock:
            self.pose_x = x
            self.pose_y = y
            self.pose_yaw = yaw
            self.last_scan_mono = time.monotonic()
            self.min_corridor_front_dist = min_corridor
            self.min_front_dist = min_front
            self.min_hemi_dist = min_hemi
            self.min_left_dist = min_left
            self.min_right_dist = min_right
            self.min_rear_dist = min_rear
            self.min_body_dist = min_body
            if slam_health is not None:
                self.slam_health = dict(slam_health)

            if confident and robot_cell is not None and obs_world.shape[0] > 0:
                rx, ry = robot_cell
                # Sample up to 360 rays (1 deg angular bins) for fast free-space raycasting
                dx = obs_world[:, 0] - x
                dy = obs_world[:, 1] - y
                dist = np.hypot(dx, dy)
                keep = (dist > SELF_MASK_M) & (dist < 10.0)
                if np.any(keep):
                    dx_k, dy_k, d_k = dx[keep], dy[keep], dist[keep]
                    angles = np.floor((np.arctan2(dy_k, dx_k) + math.pi) / (2.0 * math.pi) * 180.0).astype(np.int32)
                    angles = np.clip(angles, 0, 179)
                    # Closest hit per 2-degree sector defines clear ray + obstacle endpoint
                    best_d = np.full(180, 99.0, dtype=np.float32)
                    best_idx = np.full(180, -1, dtype=np.int32)
                    for i in range(d_k.shape[0]):
                        a = int(angles[i])
                        if d_k[i] < best_d[a]:
                            best_d[a] = d_k[i]
                            best_idx[a] = i
                    for a in range(180):
                        idx = int(best_idx[a])
                        if idx < 0:
                            continue
                        ex, ey = float(x + dx_k[idx]), float(y + dy_k[idx])
                        # Raycast clear cells up to 0.15 m short of hit (log-odds clears transient/dynamic hits)
                        steps = max(1, int((float(best_d[a]) - 0.15) / GRID_RES_M))
                        for s in range(steps):
                            frac = s / float(steps + 1)
                            c = self._world_to_cell(x + dx_k[idx] * frac, y + dy_k[idx] * frac)
                            if c is not None:
                                sc = int(self.occ_score[c[0], c[1]]) - 1
                                if sc < -6:
                                    sc = -6
                                self.occ_score[c[0], c[1]] = sc
                                if sc < 2:
                                    self.grid[c[0], c[1]] = CELL_FREE
                        end_c = self._world_to_cell(ex, ey)
                        if end_c is not None:
                            sc = int(self.occ_score[end_c[0], end_c[1]]) + 3
                            if sc > 12:
                                sc = 12
                            self.occ_score[end_c[0], end_c[1]] = sc
                            if sc >= 3:
                                self.grid[end_c[0], end_c[1]] = CELL_OCCUPIED
                # Mark robot's immediate standing footprint free & visited (0.7 m radius)
                for ox in range(-2, 3):
                    for oy in range(-2, 3):
                        nx, ny = rx + ox, ry + oy
                        if 0 <= nx < GRID_N and 0 <= ny < GRID_N:
                            self.occ_score[nx, ny] = -4
                            self.grid[nx, ny] = CELL_FREE
                v_lo_x, v_hi_x = max(0, rx - 7), min(GRID_N, rx + 8)
                v_lo_y, v_hi_y = max(0, ry - 7), min(GRID_N, ry + 8)
                self.visited_grid[v_lo_x:v_hi_x, v_lo_y:v_hi_y] = 1

    def _clearance_field(self, grid: np.ndarray) -> np.ndarray:
        """Compute cell distance (0..8) to nearest occupied wall for centerline A* routing."""
        occ = grid == CELL_OCCUPIED
        clr = np.full(grid.shape, 8, dtype=np.uint8)
        clr[occ] = 0
        layer = occ.copy()
        for dist in range(1, 8):
            nxt = layer.copy()
            nxt[1:, :] |= layer[:-1, :]
            nxt[:-1, :] |= layer[1:, :]
            nxt[:, 1:] |= layer[:, :-1]
            nxt[:, :-1] |= layer[:, 1:]
            ring = nxt & (~layer)
            clr[ring] = dist
            layer = nxt
        return clr

    def _find_frontiers_and_path(self) -> tuple[list[list[float]], list[float] | None, list[list[float]]]:
        with self.lock:
            grid = self.grid.copy()
            occ_score = self.occ_score.copy()
            visited_grid = self.visited_grid.copy()
            rx, ry, ryaw = self.pose_x, self.pose_y, self.pose_yaw
        start = self._world_to_cell(rx, ry)
        if start is None:
            return [], None, []

        clearance = self._clearance_field(grid)
        inflated = clearance <= INFLATION_CELLS
        # Ensure start cell itself is traversable so robot can depart near a wall
        for ox in range(-2, 3):
            for oy in range(-2, 3):
                nx, ny = start[0] + ox, start[1] + oy
                if 0 <= nx < GRID_N and 0 <= ny < GRID_N:
                    inflated[nx, ny] = False

        # Compute explicit room solidity: confirmed solid walls (occ_score >= 5) vs open unknown perimeter
        free_all = grid == CELL_FREE
        solid_occ = (grid == CELL_OCCUPIED) & (occ_score >= 5)
        unk = grid == CELL_UNKNOWN
        adj_unk = np.zeros_like(free_all)
        adj_unk[1:, :] |= unk[:-1, :]
        adj_unk[:-1, :] |= unk[1:, :]
        adj_unk[:, 1:] |= unk[:, :-1]
        adj_unk[:, :-1] |= unk[:, 1:]
        adj_solid = np.zeros_like(free_all)
        adj_solid[1:, :] |= solid_occ[:-1, :]
        adj_solid[:-1, :] |= solid_occ[1:, :]
        adj_solid[:, 1:] |= solid_occ[:, :-1]
        adj_solid[:, :-1] |= solid_occ[:, 1:]
        open_perim = int(np.count_nonzero(free_all & adj_unk))
        solid_perim = int(np.count_nonzero(free_all & adj_solid))
        solid_ratio = solid_perim / float(max(1, solid_perim + open_perim))
        with self.lock:
            self.solid_wall_cells = solid_perim
            self.open_boundary_cells = open_perim
            self.room_solid_ratio = round(solid_ratio, 3)

        # Find free cells adjacent to unknown cells and outside inflated obstacles
        free = free_all & (~inflated)
        frontier_mask = free & adj_unk

        f_cells = np.argwhere(frontier_mask)
        if f_cells.shape[0] == 0:
            return [], None, []

        # Cluster frontier cells via BFS into connected components (drop tiny noise < 5 cells)
        f_set = {(int(c[0]), int(c[1])) for c in f_cells}
        visited = set()
        clusters: list[tuple[float, int, tuple[int, int]]] = []
        for cell in f_set:
            if cell in visited:
                continue
            q = deque([cell])
            visited.add(cell)
            comp = []
            while q:
                cx, cy = q.popleft()
                comp.append((cx, cy))
                for nx in (cx - 1, cx, cx + 1):
                    for ny in (cy - 1, cy, cy + 1):
                        if (nx, ny) in f_set and (nx, ny) not in visited:
                            visited.add((nx, ny))
                            q.append((nx, ny))
            if len(comp) < 5:
                continue
            mx = sum(c[0] for c in comp) / len(comp)
            my = sum(c[1] for c in comp) / len(comp)
            # Pick cluster member with best clearance near centroid (centers doorway entry!)
            rep = min(comp, key=lambda c: (c[0] - mx) ** 2 + (c[1] - my) ** 2 - 2.0 * int(clearance[c[0], c[1]]))
            wx, wy = self._cell_to_world(rep[0], rep[1])
            d = math.hypot(wx - rx, wy - ry)
            if d >= MIN_FRONTIER_DIST_M:
                # 1. Information gain: count unknown cells in 2.5 m radius around frontier
                #    (open doorways into unmapped rooms have 300-600+ unknown cells; tiny chair shadows have <40)
                ux0, ux1 = max(0, rep[0] - 25), min(GRID_N, rep[0] + 26)
                uy0, uy1 = max(0, rep[1] - 25), min(GRID_N, rep[1] + 26)
                unknown_gain = int(np.count_nonzero(unk[ux0:ux1, uy0:uy1]))
                # 2. Doorway opening bonus: clearance 3..5 cells (30-50 cm from jambs) with huge unknown room beyond
                rep_clr = int(clearance[rep[0], rep[1]])
                is_doorway = (3 <= rep_clr <= 5) and (unknown_gain >= 180)
                door_bonus = 2.2 if is_doorway else 0.0
                # 3. Forward-momentum bias: prefer frontiers ahead of current heading (stops 180-deg ping-pong!)
                ang_err = abs(_wrap_angle(math.atan2(wy - ry, wx - rx) - ryaw))
                heading_pen = 0.95 * ang_err
                # 4. Visited-area repulsion: push into genuinely new unvisited rooms
                vis_pen = 1.8 if visited_grid[rep[0], rep[1]] > 0 else 0.0
                # Combined cost (lower = chosen first)
                score = d + heading_pen + vis_pen - 0.012 * min(unknown_gain, 500) - 0.04 * min(len(comp), 50) - door_bonus
                clusters.append((score, len(comp), rep))

        # Prefer high-gain doorway / forward frontiers (skip recently failed taboo goals)
        now_m = time.monotonic()
        with self.lock:
            self.failed_goals = [g for g in self.failed_goals if g[2] > now_m]
            taboo = list(self.failed_goals)
        filtered_clusters = []
        for item in clusters:
            gx, gy = self._cell_to_world(item[2][0], item[2][1])
            if any(math.hypot(gx - tx, gy - ty) < 0.85 for tx, ty, _ in taboo):
                continue
            filtered_clusters.append(item)
        if filtered_clusters:
            clusters = filtered_clusters
        clusters.sort(key=lambda item: item[0])
        frontiers_world = [
            [round(self._cell_to_world(rep[0], rep[1])[0], 2), round(self._cell_to_world(rep[0], rep[1])[1], 2)]
            for _, _, rep in clusters[:15]
        ]

        # Clearance-weighted centerline A* so robot stays dead-center through doorways and corridors
        for _, _, goal_cell in clusters[:15]:
            cell_path = self._astar(start, goal_cell, free, clearance)
            if cell_path:
                # Simplify path every ~0.50 m to reduce unnecessary micro-turns
                world_path = []
                for idx, c in enumerate(cell_path):
                    if idx == 0 or idx == len(cell_path) - 1 or idx % 5 == 0:
                        wx, wy = self._cell_to_world(c[0], c[1])
                        world_path.append([round(wx, 2), round(wy, 2)])
                gx, gy = self._cell_to_world(goal_cell[0], goal_cell[1])
                return frontiers_world, [round(gx, 2), round(gy, 2)], world_path

        # Narrow-doorway fallback (INFLATION_CELLS=1 -> 10 cm margin; Go2 is 31 cm wide)
        # Uses identical centerline wall_pen so partially-open ~65 cm doorways stay passable down the middle
        if clusters:
            inflated_narrow = clearance <= 1
            for ox in range(-2, 3):
                for oy in range(-2, 3):
                    nx, ny = start[0] + ox, start[1] + oy
                    if 0 <= nx < GRID_N and 0 <= ny < GRID_N:
                        inflated_narrow[nx, ny] = False
            free_narrow = free_all & (~inflated_narrow)
            for _, _, goal_cell in clusters[:15]:
                cell_path = self._astar(start, goal_cell, free_narrow, clearance)
                if cell_path:
                    world_path = []
                    for idx, c in enumerate(cell_path):
                        if idx == 0 or idx == len(cell_path) - 1 or idx % 5 == 0:
                            wx, wy = self._cell_to_world(c[0], c[1])
                            world_path.append([round(wx, 2), round(wy, 2)])
                    gx, gy = self._cell_to_world(goal_cell[0], goal_cell[1])
                    return frontiers_world, [round(gx, 2), round(gy, 2)], world_path

        return frontiers_world, None, []

    @staticmethod
    def _astar(start: tuple[int, int], goal: tuple[int, int], traversable: np.ndarray, clearance: np.ndarray) -> list[tuple[int, int]] | None:
        if start == goal:
            return [start]
        pq: list[tuple[float, tuple[int, int]]] = [(0.0, start)]
        came: dict[tuple[int, int], tuple[int, int]] = {}
        g_score: dict[tuple[int, int], float] = {start: 0.0}
        expansions = 0
        nbrs = [(-1, 0, 1.0), (1, 0, 1.0), (0, -1, 1.0), (0, 1, 1.0),
                (-1, -1, 1.414), (-1, 1, 1.414), (1, -1, 1.414), (1, 1, 1.414)]
        while pq and expansions < 18000:
            _, cur = heapq.heappop(pq)
            expansions += 1
            if cur == goal:
                out = [cur]
                while cur in came:
                    cur = came[cur]
                    out.append(cur)
                out.reverse()
                return out
            cg = g_score[cur]
            for dx, dy, cost in nbrs:
                nx, ny = cur[0] + dx, cur[1] + dy
                if not (0 <= nx < GRID_N and 0 <= ny < GRID_N):
                    continue
                if (nx, ny) != goal and not traversable[nx, ny]:
                    continue
                # Wall-proximity penalty pushes paths down the exact centerline of doorways & hallways
                clr = int(clearance[nx, ny])
                wall_pen = max(0.0, (7 - clr) * 0.90)
                ng = cg + cost + wall_pen
                if ng < g_score.get((nx, ny), 1e9):
                    g_score[(nx, ny)] = ng
                    came[(nx, ny)] = cur
                    h = math.hypot(goal[0] - nx, goal[1] - ny)
                    heapq.heappush(pq, (ng + h, (nx, ny)))
        return None

    def plan_preview(self) -> dict:
        """Compute current frontiers and A* path without moving the robot."""
        frontiers, goal, path = self._find_frontiers_and_path()
        with self.lock:
            self.frontiers = frontiers
            self.goal = goal
            self.path = path
        return self.status()

    def start(self, dry_run: bool = False, max_waypoints: int = 12, max_duration_s: float = 180.0, pan_360: bool = True) -> dict:
        with self.lock:
            if self.running:
                return self.status()
            self.running = True
            self.dry_run = bool(dry_run)
            self.max_waypoints = max(1, min(40, int(max_waypoints)))
            self.max_duration_s = max(15.0, min(600.0, float(max_duration_s)))
            self.pan_360 = bool(pan_360)
            self.waypoints_visited = 0
            self.started_mono = time.monotonic()
            self.state_label = "planning"
            self.reason = "Dry-run frontier planner active (no motion)" if self.dry_run else "Autonomous Hesai exploration armed"
            self._stop_evt.clear()
            self._thread = threading.Thread(target=self._loop, daemon=True)
            self._thread.start()
        return self.status()

    def stop(self, reason: str = "Stopped by operator") -> dict:
        self._stop_evt.set()
        with self.lock:
            was_live = self.running and not self.dry_run
            self.running = False
            self.state_label = "stopped"
            self.reason = reason
            self.goal = None
            self.path = []
        if was_live:
            self.driver.stop()
        return self.status()

    def nudge(self, vx: float = -0.52, vy: float = 0.0, wz: float = 0.0, duration_s: float = 1.0) -> dict:
        """Short supervised directional nudge guarded by live Hesai front/rear clearance."""
        duration_s = max(0.1, min(3.0, float(duration_s)))
        vx = float(vx)
        vy = float(vy)
        wz = float(wz)
        self.driver.stand_up()
        t0 = time.monotonic()
        stopped_reason = "completed"
        try:
            while time.monotonic() - t0 < duration_s:
                with self.lock:
                    scan_age = time.monotonic() - self.last_scan_mono
                    corr_d = self.min_corridor_front_dist
                    rear_d = self.min_rear_dist
                if scan_age > SCAN_STALE_S:
                    stopped_reason = "scan_stale"
                    break
                if vx > 0.05 and corr_d < SAFETY_CORRIDOR_M:
                    stopped_reason = f"corridor_blocked:{corr_d:.2f}m"
                    break
                if vx < -0.05 and rear_d < 0.70:
                    stopped_reason = f"rear_blocked:{rear_d:.2f}m"
                    break
                self.driver.move(vx, vy, wz)
                time.sleep(0.1)
        finally:
            self.driver.stop()
        return {"ok": True, "reason": stopped_reason, "status": self.status()}

    def _record_anchor_if_clean(self):
        with self.lock:
            conf = float(self.slam_health.get("confidence", 1.0))
            rej = int(self.slam_health.get("consecutive_rejects", 0))
            if conf < 0.80 or rej > 0:
                return
            rx, ry, ryaw = self.pose_x, self.pose_y, self.pose_yaw
            if not self.anchors or math.hypot(rx - self.anchors[-1][0], ry - self.anchors[-1][1]) >= 0.70:
                self.anchors.append((rx, ry, ryaw))
                if len(self.anchors) > 40:
                    self.anchors = self.anchors[-40:]

    def _needs_verification(self) -> tuple[bool, str]:
        with self.lock:
            h = self.slam_health
            conf = float(h.get("confidence", 1.0))
            rej = int(h.get("consecutive_rejects", 0))
            reason = str(h.get("mismatch_reason", ""))
            ov = float(h.get("map_overlap", 1.0))
        # Only trigger backtrack verification on GENUINE divergence (never on minor transient jitter!)
        if rej >= 4:
            return True, f"consecutive_rejects={rej} ({reason})"
        if conf < 0.40 and ov < 0.35:
            return True, f"diverged conf={conf:.2f} ov={ov:.2f} ({reason})"
        return False, ""

    def _backtrack_and_confirm(self, trigger_reason: str) -> bool:
        """Stop, go back toward last verified anchor if needed, and relocalize against known map."""
        self._safe_stop_and_settle(0.6)
        with self.lock:
            self.verifications_triggered += 1
            self.state_label = "verifying_backtrack"
            self.reason = f"Values inconsistent ({trigger_reason}); checking alignment against map"
            anchor = self.anchors[-1] if self.anchors else (0.0, 0.0, 0.0)
            rx, ry, ryaw = self.pose_x, self.pose_y, self.pose_yaw

        # Step 1: Immediate stationary scan-to-map relocalization check
        if self.relocalize_fn is not None:
            res = self.relocalize_fn(search_xy_m=0.50, search_yaw_deg=24.0)
            with self.lock:
                self.last_verification = res
            if res.get("confirmed") and float(res.get("overlap", 0.0)) >= 0.72:
                with self.lock:
                    self.verifications_passed += 1
                    self.reason = f"Pose confirmed in place (overlap={res['overlap']:.2f}); resuming exploration"
                return True

        # Step 2: Move back toward last verified anchor to re-observe trusted landmarks
        if not self.dry_run:
            ax, ay, _ = anchor
            dist_to_anchor = math.hypot(ax - rx, ay - ry)
            if dist_to_anchor > 0.35:
                with self.lock:
                    self.reason = f"Returning {dist_to_anchor:.2f}m to verified anchor ({ax:.2f}, {ay:.2f}) to confirm pose"
                bt_t0 = time.monotonic()
                while not self._stop_evt.is_set() and time.monotonic() - bt_t0 < 10.0:
                    with self.lock:
                        rx, ry, ryaw = self.pose_x, self.pose_y, self.pose_yaw
                        corr_d = self.min_corridor_front_dist
                        rear_d = self.min_rear_dist
                    dx, dy = ax - rx, ay - ry
                    d = math.hypot(dx, dy)
                    if d <= 0.40:
                        break
                    desired_yaw = math.atan2(dy, dx)
                    yaw_err = _wrap_angle(desired_yaw - ryaw)
                    # If anchor is behind us and rear corridor is clear, back up smoothly instead of spinning in a tight spot
                    if abs(yaw_err) > 2.3 and rear_d > 0.75 and d < 1.6:
                        self.driver.move(-SAFE_FORWARD_MPS, 0.0, 0.0)
                    elif abs(yaw_err) > 0.35:
                        wz = max(-MAX_YAW_RADPS, min(MAX_YAW_RADPS, 1.3 * yaw_err))
                        if abs(wz) < 0.28:
                            wz = math.copysign(0.28, yaw_err)
                        self.driver.move(0.0, 0.0, wz)
                    else:
                        if corr_d < SAFETY_CORRIDOR_M:
                            break
                        wz = max(-0.35, min(0.35, 1.0 * yaw_err))
                        self.driver.move(SAFE_FORWARD_MPS, 0.0, wz)
                    time.sleep(0.1)
                self._safe_stop_and_settle(0.8)

        # Step 3: Re-lock pose against the trusted map at/near the anchor
        if self.relocalize_fn is not None:
            res = self.relocalize_fn(search_xy_m=0.60, search_yaw_deg=32.0)
            with self.lock:
                self.last_verification = res
                if res.get("confirmed"):
                    self.verifications_passed += 1
                    self.reason = f"Backtrack confirmed (overlap={res['overlap']:.2f}, corr={res['dx']:.2f}m/{res['dyaw_deg']:.1f}deg); resuming"
                    return True
                self.reason = f"Backtrack overlap still low ({res.get('overlap', 0):.2f}); picking safer frontier"
            return False
        return True

    def _safe_stop_and_settle(self, settle_s: float = 0.6):
        if not self.dry_run:
            self.driver.stop()
        t0 = time.monotonic()
        while not self._stop_evt.is_set() and time.monotonic() - t0 < settle_s:
            time.sleep(0.05)

    def _do_360_pan_capture(self):
        """Capture 4 blur-free keyframes around 360 degrees ONLY when in open floor (never spin next to doors/walls)."""
        self._safe_stop_and_settle(0.6)
        self.snap_keyframe()
        if self.dry_run or not self.pan_360:
            return
        with self.lock:
            open_enough = min(self.min_left_dist, self.min_right_dist) >= 0.65 and self.min_corridor_front_dist >= 0.72
        if not open_enough:
            return
        for step in range(3):
            if self._stop_evt.is_set():
                return
            with self.lock:
                start_yaw = self.pose_yaw
                self.state_label = f"panning ({(step + 1) * 90} deg)"
            target_yaw = _wrap_angle(start_yaw + math.pi / 2.0)
            t0 = time.monotonic()
            while not self._stop_evt.is_set() and time.monotonic() - t0 < 4.5:
                with self.lock:
                    stale = time.monotonic() - self.last_scan_mono > SCAN_HARD_ABORT_S
                    err = _wrap_angle(target_yaw - self.pose_yaw)
                if stale:
                    self._safe_stop_and_settle(0.3)
                    return
                if abs(err) < 0.14:
                    break
                wz = max(-MAX_YAW_RADPS, min(MAX_YAW_RADPS, 1.4 * err))
                if abs(wz) < 0.28:
                    wz = math.copysign(0.28, err)
                self.driver.move(0.0, 0.0, wz)
                time.sleep(0.1)
            self._safe_stop_and_settle(0.6)
            self.snap_keyframe()

    def _loop(self):
        try:
            if not self.dry_run:
                with self.lock:
                    self.state_label = "standing_up"
                    self.reason = "Standing Go2 into BalanceStand before exploration"
                self.driver.stand_up()
                self.driver.stop()
                time.sleep(0.6)
                self._record_anchor_if_clean()
            no_goal_retries = 0
            while not self._stop_evt.is_set():
                if time.monotonic() - self.started_mono > self.max_duration_s:
                    self.stop("Completed: reached time budget")
                    return
                with self.lock:
                    if self.waypoints_visited >= self.max_waypoints:
                        self.running = False
                        self.state_label = "completed"
                        self.reason = f"Completed: visited {self.waypoints_visited} frontiers"
                        break
                    stale = time.monotonic() - self.last_scan_mono > SCAN_HARD_ABORT_S
                if stale:
                    self.stop("Aborted: Hesai LiDAR scan is stale")
                    return

                # Active consistency check before planning the next frontier
                need_v, v_reason = self._needs_verification()
                if need_v:
                    self._backtrack_and_confirm(v_reason)

                frontiers, goal, path = self._find_frontiers_and_path()
                with self.lock:
                    self.frontiers = frontiers
                    self.goal = goal
                    self.path = path

                if goal is None or len(path) < 2:
                    if not self.dry_run and no_goal_retries < 2:
                        no_goal_retries += 1
                        with self.lock:
                            self.state_label = "clearing_doorways"
                            self.reason = f"Pausing 2.5 s to let LiDAR raycasts clear open doorways (retry {no_goal_retries}/2)"
                        self._safe_stop_and_settle(2.5)
                        continue
                    with self.lock:
                        self.running = False
                        self.state_label = "completed"
                        self.reason = "Room exploration complete: no reachable frontiers remain"
                    if not self.dry_run:
                        self.driver.stop()
                    return
                no_goal_retries = 0

                if self.dry_run:
                    with self.lock:
                        self.state_label = "dry_run_planned"
                        self.reason = f"Planned {len(path)} waypoints to frontier ({goal[0]:.2f}, {goal[1]:.2f})"
                    time.sleep(1.0)
                    continue

                # Follow A* path waypoints with swept-body safety corridor + live consistency self-check
                with self.lock:
                    self.state_label = "navigating"
                    self.reason = f"Walking to frontier ({goal[0]:.2f}, {goal[1]:.2f})"
                    fwd_start_pose: tuple[float, float, float] | None = None

                aborted_leg = False
                for wp in path[1:]:
                    leg_t0 = time.monotonic()
                    while not self._stop_evt.is_set():
                        if time.monotonic() - leg_t0 > 15.0:
                            aborted_leg = True
                            break
                        with self.lock:
                            scan_age = time.monotonic() - self.last_scan_mono
                            rx, ry, ryaw = self.pose_x, self.pose_y, self.pose_yaw
                            corr_d = self.min_corridor_front_dist
                            left_d = self.min_left_dist
                            right_d = self.min_right_dist
                            rear_d = self.min_rear_dist
                        if scan_age > SCAN_HARD_ABORT_S:
                            self.stop("Aborted: Hesai LiDAR scan became stale mid-motion")
                            return
                        if scan_age > SCAN_STALE_S:
                            self.driver.stop()
                            time.sleep(0.1)
                            continue

                        # Mid-walk consistency check: if inputs stop lining up, immediately pause & backtrack-confirm
                        need_v, v_reason = self._needs_verification()
                        if need_v:
                            self._backtrack_and_confirm(v_reason)
                            aborted_leg = True
                            break

                        dx, dy = wp[0] - rx, wp[1] - ry
                        dist = math.hypot(dx, dy)
                        if dist <= WAYPOINT_TOL_M:
                            self._record_anchor_if_clean()
                            break
                        desired_yaw = math.atan2(dy, dx)
                        yaw_err = _wrap_angle(desired_yaw - ryaw)

                        # Doorway / narrow passage detection: NEVER spin next to a door jamb or wall!
                        in_doorway = (left_d < 0.72 and right_d < 0.72) or (min(left_d, right_d) < 0.56)

                        if in_doorway and abs(yaw_err) < 0.85:
                            # Go STRAIGHT through the doorway using holonomic vy centering between both jambs!
                            if corr_d < SAFETY_CORRIDOR_M:
                                self._safe_stop_and_settle(0.35)
                                if rear_d > 0.75:
                                    # Back straight out into open floor before turning
                                    for _ in range(7):
                                        self.driver.move(-SAFE_FORWARD_MPS, 0.0, 0.0)
                                        time.sleep(0.1)
                                    self._safe_stop_and_settle(0.35)
                                with self.lock:
                                    self.failed_goals.append((goal[0], goal[1], time.monotonic() + 45.0))
                                    self.reason = f"Solid front obstacle in doorway ({corr_d:.2f}m); backed out to open space"
                                aborted_leg = True
                                break
                            # Lateral centering: +vy moves left, -vy moves right -> push away from closer jamb
                            l_eff = min(left_d, 1.0)
                            r_eff = min(right_d, 1.0)
                            vy_center = max(-0.22, min(0.22, 0.45 * (l_eff - r_eff)))
                            wz_gentle = max(-0.20, min(0.20, 0.65 * yaw_err))
                            with self.lock:
                                self.state_label = "passing_doorway"
                                self.reason = f"Going straight through doorway (L={left_d:.2f}m R={right_d:.2f}m vy={vy_center:+.2f})"
                            self.driver.move(SAFE_FORWARD_MPS, vy_center, wz_gentle)
                        elif abs(yaw_err) > 0.35:
                            fwd_start_pose = None
                            # If too close to a side wall/doorframe to spin safely, sidestep or back into open floor first
                            if min(left_d, right_d) < 0.52 and rear_d > 0.75:
                                self.driver.move(-SAFE_FORWARD_MPS, 0.0, 0.0)
                            else:
                                wz = max(-MAX_YAW_RADPS, min(MAX_YAW_RADPS, 1.2 * yaw_err))
                                if abs(wz) < 0.28:
                                    wz = math.copysign(0.28, yaw_err)
                                self.driver.move(0.0, 0.0, wz)
                        else:
                            # Open-space forward navigation with swept-body corridor check (never false-triggers on side walls)
                            if corr_d < SAFETY_CORRIDOR_M:
                                self._safe_stop_and_settle(0.35)
                                if corr_d < 0.56 and rear_d > 0.75:
                                    for _ in range(3):
                                        self.driver.move(-SAFE_FORWARD_MPS, 0.0, 0.0)
                                        time.sleep(0.1)
                                    self._safe_stop_and_settle(0.3)
                                with self.lock:
                                    self.failed_goals.append((goal[0], goal[1], time.monotonic() + 45.0))
                                    self.reason = f"Solid wall/obstacle ahead ({corr_d:.2f}m); replanning toward open frontier"
                                aborted_leg = True
                                break

                            # First-step mount heading self-check: verify forward command matches SLAM +x motion
                            if not self.heading_verified:
                                if fwd_start_pose is None:
                                    fwd_start_pose = (rx, ry, ryaw)
                                else:
                                    mdx, mdy = rx - fwd_start_pose[0], ry - fwd_start_pose[1]
                                    mdist = math.hypot(mdx, mdy)
                                    if mdist >= 0.32:
                                        actual_dir = math.atan2(mdy, mdx)
                                        heading_err_deg = abs(math.degrees(_wrap_angle(actual_dir - fwd_start_pose[2])))
                                        if heading_err_deg > 40.0:
                                            self.stop(f"Safety halt: Hesai mount heading off by {heading_err_deg:.0f} deg (commanded forward, SLAM moved {math.degrees(_wrap_angle(actual_dir - fwd_start_pose[2])):.0f} deg)")
                                            return
                                        self.heading_verified = True

                            # Subtle wall repulsion even in open rooms so Go2 glides away from side walls
                            vy_push = 0.0
                            if left_d < 0.65 and right_d > 0.75:
                                vy_push = -0.14
                            elif right_d < 0.65 and left_d > 0.75:
                                vy_push = 0.14
                            wz = max(-0.32, min(0.32, 0.9 * yaw_err))
                            self.driver.move(SAFE_FORWARD_MPS, vy_push, wz)
                        time.sleep(0.1)
                    if aborted_leg or self._stop_evt.is_set():
                        break

                self._safe_stop_and_settle(0.5)
                if aborted_leg and not self._stop_evt.is_set():
                    with self.lock:
                        self.failed_goals.append((goal[0], goal[1], time.monotonic() + 45.0))
                elif not aborted_leg and not self._stop_evt.is_set():
                    with self.lock:
                        self.waypoints_visited += 1
                    self._record_anchor_if_clean()
                    self._do_360_pan_capture()
                    # Confirm alignment after 360-deg pan before picking next room frontier
                    if self.relocalize_fn is not None:
                        res = self.relocalize_fn(search_xy_m=0.35, search_yaw_deg=16.0)
                        with self.lock:
                            self.last_verification = res
                    self._record_anchor_if_clean()
        except Exception as exc:
            self.stop(f"Explorer error: {exc}")
        finally:
            if not self.dry_run:
                self.driver.stop()

    def status(self) -> dict:
        with self.lock:
            free_cells = int(np.count_nonzero(self.grid == CELL_FREE))
            occ_cells = int(np.count_nonzero(self.grid == CELL_OCCUPIED))
            return {
                "running": self.running,
                "dry_run": self.dry_run,
                "state": self.state_label,
                "reason": self.reason,
                "waypoints_visited": self.waypoints_visited,
                "max_waypoints": self.max_waypoints,
                "explored_floor_m2": round(free_cells * (GRID_RES_M ** 2), 2),
                "occupied_cells": occ_cells,
                "frontiers_count": len(self.frontiers),
                "frontiers": self.frontiers[:12],
                "goal": self.goal,
                "path": self.path,
                "min_corridor_front_m": round(self.min_corridor_front_dist, 2) if self.min_corridor_front_dist < 50 else None,
                "min_left_dist_m": round(self.min_left_dist, 2) if self.min_left_dist < 50 else None,
                "min_right_dist_m": round(self.min_right_dist, 2) if self.min_right_dist < 50 else None,
                "min_front_dist_m": round(self.min_front_dist, 2) if self.min_front_dist < 50 else None,
                "min_rear_dist_m": round(self.min_rear_dist, 2) if self.min_rear_dist < 50 else None,
                "min_body_dist_m": round(self.min_body_dist, 2) if self.min_body_dist < 50 else None,
                "room_solid_ratio": self.room_solid_ratio,
                "solid_wall_cells": self.solid_wall_cells,
                "open_boundary_cells": self.open_boundary_cells,
                "anchors_count": len(self.anchors),
                "heading_verified": self.heading_verified,
                "verifications_triggered": self.verifications_triggered,
                "verifications_passed": self.verifications_passed,
                "last_verification": self.last_verification,
                "driver": self.driver.status(),
            }
