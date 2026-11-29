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
GRID_HALF_M = 12.0  # 24m x 24m room window
GRID_N = int((2.0 * GRID_HALF_M) / GRID_RES_M)  # 240 x 240

CELL_UNKNOWN = 0
CELL_FREE = 1
CELL_OCCUPIED = 2

# Safety & kinematics constants (matching Go2 hardware limits in unitree/README.md)
SAFE_FORWARD_MPS = 0.55     # Go2 ignores forward velocity below ~0.5 m/s
MAX_FORWARD_MPS = 0.60
MAX_YAW_RADPS = 0.60
SAFETY_FRONT_M = 0.55       # Immediate brake if obstacle closer than 55 cm in front cone
SAFETY_BODY_M = 0.46        # Immediate brake if obstacle closer than 46 cm anywhere
SELF_MASK_M = 0.44          # Ignore Go2's own back/frame/cable returns within 44 cm of Hesai
INFLATION_CELLS = 3         # 0.30 m obstacle clearance for doorway & room frontier planning
MIN_FRONTIER_DIST_M = 0.55
WAYPOINT_TOL_M = 0.25
SCAN_STALE_S = 0.55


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
        iface: str = "enP8p1s0",
    ):
        self.snap_keyframe = snap_keyframe_fn
        self.driver = UnitreeSportDriver(iface=iface)
        self.lock = threading.Lock()

        self.grid = np.full((GRID_N, GRID_N), CELL_UNKNOWN, dtype=np.uint8)
        self.pose_x = 0.0
        self.pose_y = 0.0
        self.pose_yaw = 0.0
        self.last_scan_mono = 0.0
        self.min_front_dist = 99.0
        self.min_body_dist = 99.0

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
            self.goal = None
            self.path = []
            self.frontiers = []
            self.waypoints_visited = 0

    def ingest_scan(self, local_xyz: np.ndarray, world_xyz: np.ndarray, x: float, y: float, yaw: float):
        """Update 2D occupancy grid & live safety distances from a 10 Hz Hesai sweep."""
        # Safety bubble in robot-local frame (Hesai sits ~0.42 m above ground; body obstacles are z in [-0.28, +0.45])
        h_mask = (local_xyz[:, 2] >= -0.28) & (local_xyz[:, 2] <= 0.45)
        obs_local = local_xyz[h_mask]
        min_front = 99.0
        min_body = 99.0
        if obs_local.shape[0] > 0:
            r2d = np.hypot(obs_local[:, 0], obs_local[:, 1])
            valid_r = r2d > SELF_MASK_M  # ignore robot's own back/frame mount
            if np.any(valid_r):
                r_v = r2d[valid_r]
                x_v = obs_local[valid_r, 0]
                y_v = obs_local[valid_r, 1]
                min_body = float(np.min(r_v))
                # +/- 40 deg forward cone
                front_mask = (x_v > 0.0) & (np.abs(y_v) < x_v * 0.84)
                if np.any(front_mask):
                    min_front = float(np.min(r_v[front_mask]))

        # Update 2D occupancy grid from world points in obstacle band
        obs_world = world_xyz[h_mask]
        robot_cell = self._world_to_cell(x, y)

        with self.lock:
            self.pose_x = x
            self.pose_y = y
            self.pose_yaw = yaw
            self.last_scan_mono = time.monotonic()
            self.min_front_dist = min_front
            self.min_body_dist = min_body

            if robot_cell is not None and obs_world.shape[0] > 0:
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
                        # Raycast clear cells up to 0.15 m short of hit
                        steps = max(1, int((float(best_d[a]) - 0.15) / GRID_RES_M))
                        for s in range(steps):
                            frac = s / float(steps + 1)
                            c = self._world_to_cell(x + dx_k[idx] * frac, y + dy_k[idx] * frac)
                            if c is not None and self.grid[c[0], c[1]] != CELL_OCCUPIED:
                                self.grid[c[0], c[1]] = CELL_FREE
                        end_c = self._world_to_cell(ex, ey)
                        if end_c is not None:
                            self.grid[end_c[0], end_c[1]] = CELL_OCCUPIED
                # Mark robot's immediate standing footprint free
                for ox in range(-2, 3):
                    for oy in range(-2, 3):
                        nx, ny = rx + ox, ry + oy
                        if 0 <= nx < GRID_N and 0 <= ny < GRID_N and self.grid[nx, ny] == CELL_UNKNOWN:
                            self.grid[nx, ny] = CELL_FREE

    def _inflated_obstacles(self, grid: np.ndarray) -> np.ndarray:
        occ = grid == CELL_OCCUPIED
        inflated = occ.copy()
        for dx in range(-INFLATION_CELLS, INFLATION_CELLS + 1):
            for dy in range(-INFLATION_CELLS, INFLATION_CELLS + 1):
                if dx * dx + dy * dy > INFLATION_CELLS * INFLATION_CELLS:
                    continue
                if dx == 0 and dy == 0:
                    continue
                src_x = slice(max(0, -dx), GRID_N - max(0, dx))
                dst_x = slice(max(0, dx), GRID_N - max(0, -dx))
                src_y = slice(max(0, -dy), GRID_N - max(0, dy))
                dst_y = slice(max(0, dy), GRID_N - max(0, -dy))
                inflated[dst_x, dst_y] |= occ[src_x, src_y]
        return inflated

    def _find_frontiers_and_path(self) -> tuple[list[list[float]], list[float] | None, list[list[float]]]:
        with self.lock:
            grid = self.grid.copy()
            rx, ry = self.pose_x, self.pose_y
        start = self._world_to_cell(rx, ry)
        if start is None:
            return [], None, []

        inflated = self._inflated_obstacles(grid)
        # Ensure start cell itself is traversable so robot can depart near a wall
        for ox in range(-2, 3):
            for oy in range(-2, 3):
                nx, ny = start[0] + ox, start[1] + oy
                if 0 <= nx < GRID_N and 0 <= ny < GRID_N:
                    inflated[nx, ny] = False

        # Find free cells adjacent to unknown cells and outside inflated obstacles
        free = (grid == CELL_FREE) & (~inflated)
        unk = grid == CELL_UNKNOWN
        adj_unk = np.zeros_like(free)
        adj_unk[1:, :] |= unk[:-1, :]
        adj_unk[:-1, :] |= unk[1:, :]
        adj_unk[:, 1:] |= unk[:, :-1]
        adj_unk[:, :-1] |= unk[:, 1:]
        frontier_mask = free & adj_unk

        f_cells = np.argwhere(frontier_mask)
        if f_cells.shape[0] == 0:
            return [], None, []

        # Cluster frontier cells via BFS into connected components (drop tiny noise < 4 cells)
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
            if len(comp) < 4:
                continue
            mx = sum(c[0] for c in comp) / len(comp)
            my = sum(c[1] for c in comp) / len(comp)
            # Pick cluster member closest to centroid
            rep = min(comp, key=lambda c: (c[0] - mx) ** 2 + (c[1] - my) ** 2)
            wx, wy = self._cell_to_world(rep[0], rep[1])
            d = math.hypot(wx - rx, wy - ry)
            if d >= MIN_FRONTIER_DIST_M:
                clusters.append((d, len(comp), rep))

        # Prefer nearby large frontiers
        clusters.sort(key=lambda item: item[0] - 0.03 * min(item[1], 40))
        frontiers_world = [
            [round(self._cell_to_world(rep[0], rep[1])[0], 2), round(self._cell_to_world(rep[0], rep[1])[1], 2)]
            for _, _, rep in clusters[:15]
        ]

        # A* over free & uninflated grid to first reachable frontier
        for _, _, goal_cell in clusters[:10]:
            cell_path = self._astar(start, goal_cell, free)
            if cell_path:
                # Simplify path every ~0.35 m
                world_path = []
                for idx, c in enumerate(cell_path):
                    if idx == 0 or idx == len(cell_path) - 1 or idx % 4 == 0:
                        wx, wy = self._cell_to_world(c[0], c[1])
                        world_path.append([round(wx, 2), round(wy, 2)])
                gx, gy = self._cell_to_world(goal_cell[0], goal_cell[1])
                return frontiers_world, [round(gx, 2), round(gy, 2)], world_path

        return frontiers_world, None, []

    @staticmethod
    def _astar(start: tuple[int, int], goal: tuple[int, int], traversable: np.ndarray) -> list[tuple[int, int]] | None:
        if start == goal:
            return [start]
        pq: list[tuple[float, tuple[int, int]]] = [(0.0, start)]
        came: dict[tuple[int, int], tuple[int, int]] = {}
        g_score: dict[tuple[int, int], float] = {start: 0.0}
        expansions = 0
        nbrs = [(-1, 0, 1.0), (1, 0, 1.0), (0, -1, 1.0), (0, 1, 1.0),
                (-1, -1, 1.414), (-1, 1, 1.414), (1, -1, 1.414), (1, 1, 1.414)]
        while pq and expansions < 15000:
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
                ng = cg + cost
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

    def _safe_stop_and_settle(self, settle_s: float = 0.6):
        if not self.dry_run:
            self.driver.stop()
        t0 = time.monotonic()
        while not self._stop_evt.is_set() and time.monotonic() - t0 < settle_s:
            time.sleep(0.05)

    def _do_360_pan_capture(self):
        """Capture 4 blur-free keyframes around 360 degrees at the reached frontier."""
        self._safe_stop_and_settle(0.6)
        self.snap_keyframe()
        if self.dry_run or not self.pan_360:
            return
        for step in range(3):
            if self._stop_evt.is_set():
                return
            with self.lock:
                start_yaw = self.pose_yaw
                self.state_label = f"panning ({(step + 1) * 90} deg)"
            target_yaw = _wrap_angle(start_yaw + math.pi / 2.0)
            t0 = time.monotonic()
            while not self._stop_evt.is_set() and time.monotonic() - t0 < 4.0:
                with self.lock:
                    stale = time.monotonic() - self.last_scan_mono > SCAN_STALE_S
                    err = _wrap_angle(target_yaw - self.pose_yaw)
                    body_d = self.min_body_dist
                if stale or body_d < SAFETY_BODY_M:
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
                self.driver.stop()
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
                    stale = time.monotonic() - self.last_scan_mono > SCAN_STALE_S
                if stale:
                    self.stop("Aborted: Hesai LiDAR scan is stale")
                    return

                frontiers, goal, path = self._find_frontiers_and_path()
                with self.lock:
                    self.frontiers = frontiers
                    self.goal = goal
                    self.path = path

                if goal is None or len(path) < 2:
                    with self.lock:
                        self.running = False
                        self.state_label = "completed"
                        self.reason = "Room exploration complete: no reachable frontiers remain"
                    if not self.dry_run:
                        self.driver.stop()
                    return

                if self.dry_run:
                    with self.lock:
                        self.state_label = "dry_run_planned"
                        self.reason = f"Planned {len(path)} waypoints to frontier ({goal[0]:.2f}, {goal[1]:.2f})"
                    time.sleep(1.0)
                    continue

                # Follow A* path waypoints with live Hesai 360-deg safety shield
                with self.lock:
                    self.state_label = "navigating"
                    self.reason = f"Walking to frontier ({goal[0]:.2f}, {goal[1]:.2f})"

                aborted_leg = False
                for wp in path[1:]:
                    leg_t0 = time.monotonic()
                    while not self._stop_evt.is_set():
                        if time.monotonic() - leg_t0 > 15.0:
                            aborted_leg = True
                            break
                        with self.lock:
                            stale = time.monotonic() - self.last_scan_mono > SCAN_STALE_S
                            rx, ry, ryaw = self.pose_x, self.pose_y, self.pose_yaw
                            front_d = self.min_front_dist
                            body_d = self.min_body_dist
                        if stale:
                            self.stop("Aborted: Hesai LiDAR scan became stale mid-motion")
                            return
                        if body_d < SAFETY_BODY_M:
                            self._safe_stop_and_settle(0.4)
                            with self.lock:
                                self.reason = f"Obstacle within {body_d:.2f} m; replanning"
                            aborted_leg = True
                            break

                        dx, dy = wp[0] - rx, wp[1] - ry
                        dist = math.hypot(dx, dy)
                        if dist <= WAYPOINT_TOL_M:
                            break
                        desired_yaw = math.atan2(dy, dx)
                        yaw_err = _wrap_angle(desired_yaw - ryaw)

                        if abs(yaw_err) > 0.35:
                            wz = max(-MAX_YAW_RADPS, min(MAX_YAW_RADPS, 1.3 * yaw_err))
                            if abs(wz) < 0.28:
                                wz = math.copysign(0.28, yaw_err)
                            self.driver.move(0.0, 0.0, wz)
                        else:
                            if front_d < SAFETY_FRONT_M:
                                self._safe_stop_and_settle(0.4)
                                with self.lock:
                                    self.reason = f"Front obstacle at {front_d:.2f} m; replanning"
                                aborted_leg = True
                                break
                            wz = max(-0.45, min(0.45, 1.1 * yaw_err))
                            self.driver.move(SAFE_FORWARD_MPS, 0.0, wz)
                        time.sleep(0.1)
                    if aborted_leg or self._stop_evt.is_set():
                        break

                self._safe_stop_and_settle(0.5)
                if not aborted_leg and not self._stop_evt.is_set():
                    with self.lock:
                        self.waypoints_visited += 1
                    self._do_360_pan_capture()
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
                "min_front_dist_m": round(self.min_front_dist, 2) if self.min_front_dist < 50 else None,
                "min_body_dist_m": round(self.min_body_dist, 2) if self.min_body_dist < 50 else None,
                "driver": self.driver.status(),
            }
