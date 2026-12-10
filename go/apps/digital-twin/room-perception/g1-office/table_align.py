#!/usr/bin/env python3
"""Live Mid-360 LiDAR Table-Edge Normal Fitter & Two-Phase Square-Up Controller.

Solves Stage 2 ("walk up to a table and look directly at it, not tilted"):
  1. Takes live levelled robot-frame Mid-360 points (X forward, Y left, Z = height above floor).
  2. Isolates the nearest front table cluster at tabletop/apron height (z in [0.42, 0.92] m).
  3. Extracts the front-most angular silhouette (minimum range per 1.5-deg azimuth bin) so tabletop
     interior points or distant walls never bias the angle.
  4. Fits the front edge line via RANSAC + orthogonal TLS refinement -> exact perpendicular distance,
     skew/tilt angle `yaw_err_deg`, and lateral center offset `lateral_offset_m` (~1-2 cm, ~1 deg!).
  5. Computes clean two-phase square-up commands:
       Phase 1 (align_angle):    rotate in place until |yaw_err_deg| <= 3.5 deg (never walk skewed!)
       Phase 2 (center_lateral): sidestep + yaw-hold to center on table edge
       Phase 3 (creep_forward):  creep straight forward with active yaw-hold to target standoff
       Phase 4 (docked_square):  stop squarely facing the table
"""

from __future__ import annotations

import math
from typing import Any

import cv2
import numpy as np


def _fit_line_tls(pts_xy: np.ndarray) -> tuple[np.ndarray, np.ndarray, float]:
    """Orthogonal Total Least Squares fit on 2D points -> (midpoint, unit_normal, rmse_m).
    Normal is oriented toward the origin (robot at 0,0) so `n @ midpoint < 0`."""
    mid = pts_xy.mean(axis=0)
    centered = pts_xy - mid
    _, _, vt = np.linalg.svd(centered, full_matrices=False)
    normal = vt[-1]  # eigenvector with smallest singular value
    normal = normal / max(float(np.linalg.norm(normal)), 1e-9)
    # Orient normal to point FROM table TOWARD robot (0, 0), so dot(normal, -mid) > 0 => dot(normal, mid) < 0
    if float(np.dot(normal, mid)) > 0.0:
        normal = -normal
    signed_d = centered @ normal
    rmse = float(np.sqrt(np.mean(signed_d ** 2)))
    return mid, normal, rmse


def extract_camera_table_yaw(camera_rgb: np.ndarray, camera_pitch_deg: float = 47.0) -> dict[str, Any]:
    """Estimate yaw skew relative to a close tabletop front edge directly from G1's downward RealSense image.

    For a horizontal table front edge viewed by a camera pitched down by alpha, an image line with slope dv/du
    corresponds to robot yaw error theta = atan(-slope / sin(alpha)) (+ = turn left/CCW to face edge squarely).
    """
    if camera_rgb is None or camera_rgb.size == 0:
        return {"detected": False, "reason": "no_camera"}
    img = camera_rgb
    H, W = img.shape[:2]
    # Crop bottom 36 px caption strip if present and focus on central tabletop region
    y0, y1 = int(0.05 * H), int(0.82 * H)
    roi = img[y0:y1, :]
    gray = cv2.cvtColor(roi, cv2.COLOR_RGB2GRAY) if roi.ndim == 3 else roi
    blur = cv2.GaussianBlur(gray, (5, 5), 1.0)
    edges = cv2.Canny(blur, 45, 135)
    lines = cv2.HoughLinesP(edges, 1, np.pi / 180.0, threshold=45, minLineLength=int(0.18 * W), maxLineGap=18)
    if lines is None or len(lines) == 0:
        return {"detected": False, "reason": "no_camera_edge_lines"}

    sin_a = math.sin(math.radians(camera_pitch_deg))
    cands = []
    for ln in lines.reshape(-1, 4):
        x1, y1_l, x2, y2_l = map(float, ln)
        if x2 < x1:
            x1, y1_l, x2, y2_l = x2, y2_l, x1, y1_l
        dx, dy = x2 - x1, y2_l - y1_l
        length = math.hypot(dx, dy)
        if dx < 20.0 or length < 0.18 * W:
            continue
        slope = dy / dx
        # Keep near-horizontal front-edge candidates (|slope| <= 0.75 -> |yaw_err| <= ~45 deg)
        if abs(slope) > 0.75:
            continue
        # Prefer long lines with strong contrast across them (real tabletop edge vs faint floor plank seam)
        ym = 0.5 * (y1_l + y2_l)
        xm = 0.5 * (x1 + x2)
        cands.append((length, slope, (x1, y1_l + y0, x2, y2_l + y0), xm, ym))

    if not cands:
        return {"detected": False, "reason": "no_horizontal_table_edge"}

    # Cluster slopes within 0.08 of the longest supporting group (weighted median slope)
    cands.sort(key=lambda c: -c[0])
    best_group = []
    best_weight = 0.0
    for _, s0, *_ in cands[:8]:
        grp = [c for c in cands if abs(c[1] - s0) <= 0.09]
        w = sum(c[0] for c in grp)
        if w > best_weight:
            best_weight = w
            best_group = grp

    weights = np.array([c[0] for c in best_group], dtype=np.float64)
    slopes = np.array([c[1] for c in best_group], dtype=np.float64)
    med_slope = float(np.average(slopes, weights=weights))
    yaw_err_rad = math.atan(-med_slope / max(sin_a, 0.2))
    rep = max(best_group, key=lambda c: c[0])
    x1, y1_f, x2, y2_f = rep[2]
    # Horizontal offset of edge midpoint in image (-1 left .. +1 right -> +lateral_hint means table is to robot left)
    lat_hint = float((0.5 * W - 0.5 * (x1 + x2)) / (0.5 * W))
    return {
        "detected": True,
        "yaw_err_rad": round(yaw_err_rad, 4),
        "yaw_err_deg": round(math.degrees(yaw_err_rad), 2),
        "image_slope": round(med_slope, 4),
        "line_px": [round(x1, 1), round(y1_f, 1), round(x2, 1), round(y2_f, 1)],
        "support_px": round(best_weight, 1),
        "lateral_hint_norm": round(lat_hint, 3),
    }


def extract_front_table_edge(
    pts_robot_zfloor: np.ndarray,
    z_min: float = 0.18,
    z_max: float = 0.92,
    x_min: float = 0.22,
    x_max: float = 2.20,
    y_max: float = 0.90,
    inlier_tol_m: float = 0.032,
    min_edge_width_m: float = 0.14,
    min_inliers: int = 5,
    camera_rgb: np.ndarray | None = None,
    camera_pitch_deg: float = 47.0,
) -> dict[str, Any]:
    """Detect the front edge of the nearest table in front of G1 from Mid-360 LiDAR (+ optional camera fusion)."""
    pts = np.asarray(pts_robot_zfloor, dtype=np.float64)
    cam_edge = extract_camera_table_yaw(camera_rgb, camera_pitch_deg=camera_pitch_deg) if camera_rgb is not None else {"detected": False}
    if pts.ndim != 2 or pts.shape[1] != 3 or len(pts) == 0:
        return {"detected": False, "reason": "empty_points", "camera_edge": cam_edge}

    # 1. Crop front table band (includes lower shelf/base + tabletop rim; excludes floor & side walls beyond y_max)
    m = (
        (pts[:, 0] >= x_min) & (pts[:, 0] <= x_max)
        & (np.abs(pts[:, 1]) <= y_max)
        & (pts[:, 2] >= z_min) & (pts[:, 2] <= z_max)
    )
    cand = pts[m]
    if len(cand) < 10:
        return {"detected": False, "reason": "too_few_table_band_points", "band_points": int(len(cand)), "camera_edge": cam_edge}

    # 2. Front-most angular silhouette (0.8-deg fine azimuth bins -> high resolution even on 45-60 cm tables!)
    r = np.hypot(cand[:, 0], cand[:, 1])
    az_deg = np.degrees(np.arctan2(cand[:, 1], cand[:, 0]))
    az_bin = np.floor((az_deg + 90.0) / 0.8).astype(np.int32)

    sil_pts = []
    for b in np.unique(az_bin):
        mb = az_bin == b
        idx_local = np.flatnonzero(mb)
        rb = r[idx_local]
        k = max(0, int(0.10 * (len(rb) - 1)))
        pick = idx_local[np.argpartition(rb, k)[k]]
        sil_pts.append(cand[pick, :2])
    sil = np.asarray(sil_pts, dtype=np.float64)
    if len(sil) < min_inliers:
        return {"detected": False, "reason": "too_few_silhouette_points", "silhouette_points": int(len(sil)), "camera_edge": cam_edge}

    # 3. Focus on the foreground table (if camera sees a crisp tabletop edge on one side, reject opposite-side furniture like sofas!)
    sil_r = np.hypot(sil[:, 0], sil[:, 1])
    if cam_edge.get("detected") and float(cam_edge.get("support_px", 0.0)) >= 200.0:
        lat_hint = float(cam_edge.get("lateral_hint_norm", 0.0))
        # Camera FOV half-width at distance r is ~0.52*r; keep points on the camera-seen side of the table
        if abs(lat_hint) > 0.15:
            side_mask = (sil[:, 1] >= -0.25) if lat_hint > 0 else (sil[:, 1] <= 0.25)
            if side_mask.sum() >= min_inliers:
                sil = sil[side_mask]
                sil_r = np.hypot(sil[:, 0], sil[:, 1])

    r_near = float(np.quantile(sil_r, 0.15))
    near_sil = sil[sil_r <= r_near + 0.60]
    if len(near_sil) < min_inliers:
        near_sil = sil

    # 4. Deterministic RANSAC over pairs of silhouette points to find the dominant straight front edge
    n_sil = len(near_sil)
    best_inliers = None
    best_score = -1e9
    cam_yaw = float(cam_edge["yaw_err_rad"]) if cam_edge.get("detected") else None

    rng = np.random.default_rng(7)
    if n_sil <= 65:
        pairs = [(i, j) for i in range(n_sil) for j in range(i + 1, n_sil)]
    else:
        pairs = [(int(rng.integers(n_sil)), int(rng.integers(n_sil))) for _ in range(1000)]

    for i, j in pairs:
        if i == j:
            continue
        v = near_sil[j] - near_sil[i]
        L = float(np.hypot(v[0], v[1]))
        if L < 0.08:
            continue
        nx, ny = -v[1] / L, v[0] / L
        d = np.abs((near_sil[:, 0] - near_sil[i, 0]) * nx + (near_sil[:, 1] - near_sil[i, 1]) * ny)
        inl = d <= inlier_tol_m
        cnt = int(inl.sum())
        if cnt < min_inliers:
            continue
        t_proj = (near_sil[inl, 0] - near_sil[i, 0]) * (v[0] / L) + (near_sil[inl, 1] - near_sil[i, 1]) * (v[1] / L)
        order = np.argsort(t_proj)
        ts = t_proj[order]
        breaks = np.flatnonzero(np.diff(ts) > 0.16) + 1
        runs = np.split(np.flatnonzero(inl)[order], breaks)
        best_run = max(runs, key=len)
        if len(best_run) < min_inliers:
            continue
        run_pts = near_sil[best_run]
        span = float(np.linalg.norm(run_pts[-1] - run_pts[0]))
        if span < min_edge_width_m:
            continue
        # Compute candidate inward normal & angle for camera-consistency scoring
        rmid, rnorm, _ = _fit_line_tls(run_pts)
        ru_in = -rnorm
        cand_yaw = math.atan2(float(ru_in[1]), float(ru_in[0]))
        mid_r = float(np.linalg.norm(rmid))
        lat_pen = abs(float(rmid[1]))
        cam_bonus = 0.0
        if cam_yaw is not None:
            yaw_diff = abs(((cand_yaw - cam_yaw + math.pi) % (2 * math.pi)) - math.pi)
            if yaw_diff < math.radians(25.0):
                cam_bonus = 12.0 * (1.0 - yaw_diff / math.radians(25.0))
            elif yaw_diff > math.radians(40.0):
                cam_bonus = -10.0
        score = len(best_run) + 10.0 * min(span, 1.2) - 4.0 * mid_r - 2.5 * lat_pen + cam_bonus
        if score > best_score:
            best_score = score
            best_inliers = best_run

    # If camera sees a strong tabletop edge (>250 px) and best LiDAR edge disagrees wildly (>35 deg),
    # prefer LiDAR range + Camera tabletop angle over an unrelated side cushion/wall!
    if best_inliers is not None and cam_yaw is not None and float(cam_edge.get("support_px", 0.0)) >= 250.0:
        _, rn_chk, _ = _fit_line_tls(near_sil[best_inliers])
        chk_yaw = math.atan2(float(-rn_chk[1]), float(-rn_chk[0]))
        if abs(((chk_yaw - cam_yaw + math.pi) % (2 * math.pi)) - math.pi) > math.radians(35.0):
            best_inliers = None

    # If LiDAR alone couldn't span a long enough straight segment (e.g. close cantilevered tabletop),
    # fuse LiDAR nearest range + Camera tabletop front-edge angle!
    if best_inliers is None:
        if cam_edge.get("detected"):
            p_center = near_sil.mean(axis=0)
            yaw_err_rad = float(cam_edge["yaw_err_rad"])
            u_in = np.array([math.cos(yaw_err_rad), math.sin(yaw_err_rad)], dtype=np.float64)
            u_tan = np.array([-u_in[1], u_in[0]], dtype=np.float64)
            dist_m = float(np.dot(p_center, u_in))
            lat_m = float(np.dot(p_center, u_tan))
            return {
                "detected": True,
                "source": "lidar_range_plus_camera_edge",
                "dist_m": round(dist_m, 4),
                "yaw_err_rad": round(yaw_err_rad, 4),
                "yaw_err_deg": round(math.degrees(yaw_err_rad), 2),
                "lateral_offset_m": round(lat_m, 4),
                "edge_width_m": round(float(np.linalg.norm(near_sil.max(axis=0) - near_sil.min(axis=0))), 3),
                "table_height_m": round(float(np.quantile(cand[:, 2], 0.90)), 3),
                "inliers": int(len(near_sil)),
                "rmse_cm": None,
                "edge_left_xy": [round(float(p_center[0] + 0.25 * u_tan[0]), 4), round(float(p_center[1] + 0.25 * u_tan[1]), 4)],
                "edge_right_xy": [round(float(p_center[0] - 0.25 * u_tan[0]), 4), round(float(p_center[1] - 0.25 * u_tan[1]), 4)],
                "edge_center_xy": [round(float(p_center[0]), 4), round(float(p_center[1]), 4)],
                "inward_normal_xy": [round(float(u_in[0]), 4), round(float(u_in[1]), 4)],
                "camera_edge": cam_edge,
            }
        return {"detected": False, "reason": "no_straight_front_edge_found", "silhouette_points": int(len(near_sil)), "camera_edge": cam_edge}

    edge_pts = near_sil[best_inliers]
    mid, normal, rmse = _fit_line_tls(edge_pts)
    u_in = -normal
    u_tan = np.array([-u_in[1], u_in[0]], dtype=np.float64)

    t_vals = (edge_pts - mid) @ u_tan
    p_right = mid + float(t_vals.min()) * u_tan
    p_left = mid + float(t_vals.max()) * u_tan
    p_center = 0.5 * (p_left + p_right)
    edge_width = float(t_vals.max() - t_vals.min())

    lidar_yaw_rad = math.atan2(float(u_in[1]), float(u_in[0]))
    source = "lidar_front_edge"
    yaw_err_rad = lidar_yaw_rad
    # If LiDAR edge is narrow (< 0.32 m) and camera sees a crisp front edge within 25 deg, blend for stability!
    if cam_edge.get("detected") and edge_width < 0.35:
        cam_yaw = float(cam_edge["yaw_err_rad"])
        if abs(cam_yaw - lidar_yaw_rad) < math.radians(28.0):
            yaw_err_rad = 0.55 * lidar_yaw_rad + 0.45 * cam_yaw
            u_in = np.array([math.cos(yaw_err_rad), math.sin(yaw_err_rad)], dtype=np.float64)
            u_tan = np.array([-u_in[1], u_in[0]], dtype=np.float64)
            source = "lidar_plus_camera_fused"

    dist_m = float(np.dot(p_center, u_in))
    lateral_offset_m = float(np.dot(p_center, u_tan))

    d_all_edge = np.abs((cand[:, 0] - mid[0]) * normal[0] + (cand[:, 1] - mid[1]) * normal[1])
    table_z_top = float(np.quantile(cand[d_all_edge <= 0.15, 2], 0.90)) if (d_all_edge <= 0.15).any() else float(np.median(cand[:, 2]))

    return {
        "detected": True,
        "source": source,
        "dist_m": round(dist_m, 4),
        "yaw_err_rad": round(yaw_err_rad, 4),
        "yaw_err_deg": round(math.degrees(yaw_err_rad), 2),
        "lidar_yaw_err_deg": round(math.degrees(lidar_yaw_rad), 2),
        "lateral_offset_m": round(lateral_offset_m, 4),
        "edge_width_m": round(edge_width, 3),
        "table_height_m": round(table_z_top, 3),
        "inliers": int(len(edge_pts)),
        "rmse_cm": round(rmse * 100.0, 2),
        "edge_left_xy": [round(float(p_left[0]), 4), round(float(p_left[1]), 4)],
        "edge_right_xy": [round(float(p_right[0]), 4), round(float(p_right[1]), 4)],
        "edge_center_xy": [round(float(p_center[0]), 4), round(float(p_center[1]), 4)],
        "inward_normal_xy": [round(float(u_in[0]), 4), round(float(u_in[1]), 4)],
        "camera_edge": cam_edge,
    }


def compute_square_up_command(
    edge: dict[str, Any],
    standoff_m: float = 0.55,
    angle_tol_deg: float = 3.5,
    dist_tol_m: float = 0.04,
    lateral_tol_m: float = 0.08,
    target_lateral_offset_m: float = 0.0,
) -> dict[str, Any]:
    """Two-phase square-up velocity controller + exact perpendicular docking target pose in robot frame."""
    if not edge.get("detected"):
        return {
            "phase": "no_table",
            "docked": False,
            "cmd": {"vx": 0.0, "vy": 0.0, "vyaw": 0.0},
            "reason": edge.get("reason", "not_detected"),
        }

    dist_m = float(edge["dist_m"])
    yaw_err_rad = float(edge["yaw_err_rad"])
    yaw_err_deg = float(edge["yaw_err_deg"])
    lat_err = float(edge["lateral_offset_m"]) - float(target_lateral_offset_m)
    dist_err = dist_m - float(standoff_m)

    # Exact perpendicular dock pose in current robot frame: standoff_m back from edge center along outward normal
    p_center = np.asarray(edge["edge_center_xy"], dtype=np.float64)
    u_in = np.asarray(edge["inward_normal_xy"], dtype=np.float64)
    u_tan = np.array([-u_in[1], u_in[0]], dtype=np.float64)
    dock_xy = p_center + float(target_lateral_offset_m) * u_tan - float(standoff_m) * u_in

    # Phase selection: NEVER walk forward while tilted!
    if abs(yaw_err_deg) > angle_tol_deg:
        phase = "align_angle"
        vx = 0.0
        vy = 0.0
        vyaw = float(np.clip(0.9 * yaw_err_rad, -0.35, 0.35))
        if abs(vyaw) < 0.08:
            vyaw = math.copysign(0.08, yaw_err_rad)
        docked = False
    elif abs(lat_err) > lateral_tol_m and dist_err > -0.05:
        phase = "center_lateral"
        vx = 0.0
        vy = float(np.clip(0.6 * lat_err, -0.16, 0.16))
        if abs(vy) < 0.05:
            vy = math.copysign(0.05, lat_err)
        vyaw = float(np.clip(0.8 * yaw_err_rad, -0.20, 0.20))
        docked = False
    elif abs(dist_err) > dist_tol_m:
        phase = "creep_forward" if dist_err > 0 else "back_up"
        vx = float(np.clip(0.45 * dist_err, -0.14, 0.18))
        if abs(vx) < 0.05:
            vx = math.copysign(0.05, dist_err)
        vy = float(np.clip(0.4 * lat_err, -0.08, 0.08))
        vyaw = float(np.clip(0.8 * yaw_err_rad, -0.20, 0.20))
        docked = False
    else:
        phase = "docked_square"
        vx, vy, vyaw = 0.0, 0.0, 0.0
        docked = True

    return {
        "phase": phase,
        "docked": docked,
        "standoff_m": round(standoff_m, 3),
        "dist_err_m": round(dist_err, 4),
        "yaw_err_deg": round(yaw_err_deg, 2),
        "lateral_err_m": round(lat_err, 4),
        "cmd": {"vx": round(vx, 3), "vy": round(vy, 3), "vyaw": round(vyaw, 3)},
        "dock_pose_robot": {
            "x": round(float(dock_xy[0]), 4),
            "y": round(float(dock_xy[1]), 4),
            "yaw_deg": round(yaw_err_deg, 2),
        },
    }
