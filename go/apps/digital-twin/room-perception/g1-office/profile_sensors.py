#!/usr/bin/env python3
"""Empirical sensor realism profiler for real Unitree G1 Mid-360 LiDAR + RealSense camera data.

Compares all 1,118 real levelled 0.1 s LiDAR frames and 258 camera frames from
walk `20261105-214139` against the MuJoCo office scene (`office.xml`), extracting:
  1. True Mid-360 angular coverage & 5-ring (360-beam) mapping fill rates
  2. Range- and elevation-conditioned residual & heavy-tail outlier models
  3. Real gait roll/pitch/z sway & angular velocity statistics
  4. Real RealSense camera photometric, vignetting, noise, and gyro-coupled motion blur stats
"""

from __future__ import annotations

import glob
import json
import math
import os
import time
from pathlib import Path

import cv2
import mujoco
import numpy as np

BASE = Path("/home/wendy/g1-sensor-realism-20261206")
OUT = BASE / "outputs"
OUT.mkdir(parents=True, exist_ok=True)

# jo/world-model 5-ring layout
RING_ELEVS_DEG = np.array([-30.0, -15.0, 0.0, 15.0, 30.0], dtype=np.float64)
AZ_BINS = 72  # 5 deg azimuth bins (360 beams total = 5 * 72)
MOUNT_UP_L = np.array([0.378, 0.006, -0.926], dtype=np.float64)


def robot_axes_in_lidar(forward_l: np.ndarray) -> np.ndarray:
    """3x3 matrix R_rl whose rows are [x_fwd, y_left, z_up] of the robot expressed in LiDAR frame L."""
    z = MOUNT_UP_L / np.linalg.norm(MOUNT_UP_L)
    x = forward_l - (forward_l @ z) * z
    x /= np.linalg.norm(x)
    y = np.cross(z, x)
    return np.stack([x, y, z], axis=0)


def check_bvh_equivalence(m_bvh, d_bvh, m_nobvh, d_nobvh, origin, dirs):
    n = len(dirs)
    g1, r1 = np.empty(n, np.int32), np.empty(n, np.float64)
    g2, r2 = np.empty(n, np.int32), np.empty(n, np.float64)
    mujoco.mj_multiRay(m_bvh, d_bvh, origin, dirs.reshape(-1), None, 1, -1, g1, r1, None, n, 20.0)
    mujoco.mj_multiRay(m_nobvh, d_nobvh, origin, dirs.reshape(-1), None, 1, -1, g2, r2, None, n, 20.0)
    diff = np.abs(r1 - r2)
    return float(np.max(diff)), float(np.mean(diff > 1e-4))


def project_points_to_360_beams(xyz_robot_level: np.ndarray, elev_half_deg: float = 4.0) -> np.ndarray:
    """Project real 3D points (in robot-level frame: X fwd, Y left, Z up) onto jo/world-model's 5x72=360 beams.

    Matches `go/simulator/g1/tools/lidar_scorer.py` BEAMS layout:
      ring 0..4 = [-30, -15, 0, 15, 30] deg elevation, 72 azimuths (every 5 deg from -180 to +175).
    Returns float32 array of shape (360,), 0.0 where no real return fell in that angular bin.
    """
    r = np.linalg.norm(xyz_robot_level, axis=1)
    ok = (r > 0.35) & (r < 15.0)
    pts = xyz_robot_level[ok]
    r = r[ok]
    az = np.arctan2(pts[:, 1], pts[:, 0])  # [-pi, pi]
    el_deg = np.degrees(np.arcsin(np.clip(pts[:, 2] / r, -1.0, 1.0)))

    # Azimuth bin: match BEAMS = ring*360 + k*5 where k=0..71 corresponds to angle -pi + k*(2*pi/72)
    az_idx = np.floor(((az + np.pi) / (2.0 * np.pi)) * AZ_BINS + 0.5).astype(np.int32) % AZ_BINS

    scan = np.zeros(len(RING_ELEVS_DEG) * AZ_BINS, dtype=np.float32)
    for ring_i, target_el in enumerate(RING_ELEVS_DEG):
        mask = np.abs(el_deg - target_el) <= elev_half_deg
        if not np.any(mask):
            continue
        bins = az_idx[mask]
        dists = r[mask]
        # Per-bin median (robust to stray edge hits)
        order = np.argsort(bins)
        bins_s = bins[order]
        dists_s = dists[order]
        uniq, starts, counts = np.unique(bins_s, return_index=True, return_counts=True)
        for u, s, c in zip(uniq, starts, counts):
            scan[ring_i * AZ_BINS + u] = float(np.median(dists_s[s : s + c]))
    return scan


def make_360_beam_dirs_robot() -> np.ndarray:
    """Unit directions in robot-level frame (X fwd, Y left, Z up) for the 5x72=360 jo/world-model beams."""
    az = np.arange(AZ_BINS, dtype=np.float64) * (2.0 * np.pi / AZ_BINS) - np.pi
    dirs = []
    for el_deg in RING_ELEVS_DEG:
        el = math.radians(el_deg)
        ce, se = math.cos(el), math.sin(el)
        d = np.stack([ce * np.cos(az), ce * np.sin(az), np.full_like(az, se)], axis=1)
        dirs.append(d)
    return np.concatenate(dirs, axis=0)


def profile_lidar():
    t0 = time.perf_counter()
    meta = json.load(open(BASE / "20261105-214139/meta.json"))
    lv = np.load(BASE / "build-level2/level3d.npz")
    poses3d = np.load(BASE / "build-level2/poses3d.npy").copy()
    poses3d[:, 2, 3] -= float(lv["floor_z"])
    trail = np.load(BASE / "build-level2/trail.npy")

    lidar_dt = np.dtype([("t", "<f8"), ("x", "<i2"), ("y", "<i2"), ("z", "<i2"), ("r", "|u1")])
    pts = np.memmap(BASE / "20261105-214139/lidar.bin", dtype=lidar_dt, mode="r")

    state_dt = np.dtype([
        ("t_host", "<f8"), ("tick", "<u4"), ("quat", "<f4", (4,)), ("gyro", "<f4", (3,)),
        ("acc", "<f4", (3,)), ("rpy", "<f4", (3,)), ("q", "<f4", (12,)), ("dq", "<f4", (12,)),
    ])
    st = np.memmap(BASE / "20261105-214139/g1_state.bin", dtype=state_dt, mode="r")

    m_bvh = mujoco.MjModel.from_xml_path(str(BASE / "scene-c3-close2/office.xml"))
    d_bvh = mujoco.MjData(m_bvh)
    mujoco.mj_forward(m_bvh, d_bvh)

    m_nobvh = mujoco.MjModel.from_xml_path(str(BASE / "scene-c3-close2/office.xml"))
    m_nobvh.body_bvhadr[:] = -1
    d_nobvh = mujoco.MjData(m_nobvh)
    mujoco.mj_forward(m_nobvh, d_nobvh)

    # Verify BVH in MuJoCo 4.0 matches exact brute-force raycast
    dirs360 = make_360_beam_dirs_robot()
    max_diff, frac_diff = check_bvh_equivalence(m_bvh, d_bvh, m_nobvh, d_nobvh, poses3d[100, :3, 3], dirs360)
    print(f"[BVH check] MuJoCo {mujoco.__version__}: max_diff={max_diff:.6f} m, frac>0.1mm={frac_diff:.4f}", flush=True)
    use_m, use_d = (m_bvh, d_bvh) if max_diff < 1e-3 else (m_nobvh, d_nobvh)

    fwd_l = np.asarray(meta["mapper_at_start"]["forward_l"], dtype=np.float64)
    R_rl = robot_axes_in_lidar(fwd_l)  # maps L -> R_mount (robot body frame at start)

    F = len(poses3d)
    t_frames = lv["t"]

    # Collect per-frame 360-beam real vs expected scans & raw Mid-360 ray statistics
    real_360 = np.zeros((F, 360), dtype=np.float32)
    sim_360 = np.zeros((F, 360), dtype=np.float32)
    robot_poses_xyyaw = np.zeros((F, 3), dtype=np.float32)
    robot_z = np.zeros(F, dtype=np.float32)

    # Angular density map in robot-level frame: 72 az (-180..180) x 36 el (-90..90)
    az_el_hist = np.zeros((72, 36), dtype=np.int64)
    # Sampled raw-ray residuals (every 2nd frame, up to 2500 rays/frame -> ~1.4M rays)
    raw_r_sim_list, raw_r_real_list, raw_el_list, raw_az_list, raw_int_list = [], [], [], [], []
    pts_per_frame = []

    geomid = np.empty(360, dtype=np.int32)
    dist360 = np.empty(360, dtype=np.float64)

    for f in range(F):
        t_f = t_frames[f]
        i0 = int(np.searchsorted(pts["t"], t_f - 0.05))
        i1 = int(np.searchsorted(pts["t"], t_f + 0.05))
        if i1 <= i0:
            continue
        xyz_l = np.stack([pts["x"][i0:i1], pts["y"][i0:i1], pts["z"][i0:i1]], axis=1).astype(np.float64) * 1e-3
        inten = pts["r"][i0:i1].astype(np.float32)
        r_raw = np.linalg.norm(xyz_l, axis=1)
        ok = (r_raw > 0.35) & (r_raw < 15.0)
        xyz_l, r_raw, inten = xyz_l[ok], r_raw[ok], inten[ok]
        pts_per_frame.append(len(xyz_l))

        T = poses3d[f]
        R_wl = T[:3, :3]
        origin = T[:3, 3]

        # Robot horizontal heading in world frame from forward_l projected onto XY plane
        fwd_w = R_wl @ R_rl[0]
        yaw = math.atan2(fwd_w[1], fwd_w[0])
        robot_poses_xyyaw[f] = [origin[0], origin[1], yaw]
        robot_z[f] = origin[2]

        # Level robot frame in world: X = [cos(yaw), sin(yaw), 0], Y = [-sin(yaw), cos(yaw), 0], Z = [0, 0, 1]
        cy, sy = math.cos(yaw), math.sin(yaw)
        R_wr = np.array([[cy, -sy, 0.0], [sy, cy, 0.0], [0.0, 0.0, 1.0]], dtype=np.float64)

        # Transform real LiDAR points into world then into level robot frame
        pts_w_rel = xyz_l @ R_wl.T
        pts_r_level = pts_w_rel @ R_wr  # (R_wr^T @ v) = v @ R_wr

        # Angular density histogram in robot-level frame
        az = np.arctan2(pts_r_level[:, 1], pts_r_level[:, 0])
        el = np.degrees(np.arcsin(np.clip(pts_r_level[:, 2] / r_raw, -1.0, 1.0)))
        az_b = np.clip(((az + np.pi) / (2.0 * np.pi) * 72).astype(np.int32), 0, 71)
        el_b = np.clip(((el + 90.0) / 180.0 * 36).astype(np.int32), 0, 35)
        np.add.at(az_el_hist, (az_b, el_b), 1)

        # Project real scan onto jo/world-model 360 beams
        real_360[f] = project_points_to_360_beams(pts_r_level, elev_half_deg=4.0)

        # Cast ideal 360 beams in MuJoCo from same level robot pose
        dirs360_w = dirs360 @ R_wr.T
        mujoco.mj_multiRay(use_m, use_d, origin, dirs360_w.reshape(-1), None, 1, -1, geomid, dist360, None, 360, 15.0)
        s360 = np.where((dist360 > 0.35) & (dist360 < 15.0), dist360, 0.0).astype(np.float32)
        sim_360[f] = s360

        # Sample raw rays every 2nd frame for high-resolution residual profiling
        if f % 2 == 0 and len(xyz_l) > 0:
            step = max(1, len(xyz_l) // 2500)
            sub_w = pts_w_rel[::step]
            sub_r = r_raw[::step]
            sub_el = el[::step]
            sub_az = az[::step]
            sub_int = inten[::step]
            dirs_sub = sub_w / sub_r[:, None]
            ns = len(dirs_sub)
            g_sub = np.empty(ns, dtype=np.int32)
            d_sub = np.empty(ns, dtype=np.float64)
            mujoco.mj_multiRay(use_m, use_d, origin, dirs_sub.reshape(-1), None, 1, -1, g_sub, d_sub, None, ns, 20.0)
            hit = (d_sub > 0.35) & (d_sub < 15.0)
            raw_r_sim_list.append(d_sub[hit].astype(np.float32))
            raw_r_real_list.append(sub_r[hit].astype(np.float32))
            raw_el_list.append(sub_el[hit].astype(np.float32))
            raw_az_list.append(sub_az[hit].astype(np.float32))
            raw_int_list.append(sub_int[hit].astype(np.float32))

    raw_r_sim = np.concatenate(raw_r_sim_list)
    raw_r_real = np.concatenate(raw_r_real_list)
    raw_el = np.concatenate(raw_el_list)
    raw_az = np.concatenate(raw_az_list)
    raw_int = np.concatenate(raw_int_list)
    raw_res = raw_r_real - raw_r_sim  # negative = foreground occlusion; positive = pass-through/gap

    # Range-conditioned stats
    range_edges = [0.35, 1.5, 3.0, 5.0, 8.0, 15.0]
    range_stats = []
    for a, b in zip(range_edges[:-1], range_edges[1:]):
        m = (raw_r_sim >= a) & (raw_r_sim < b)
        if m.sum() < 100:
            continue
        res = raw_res[m]
        med = float(np.median(res))
        mad_sigma = float(1.4826 * np.median(np.abs(res - med)))
        range_stats.append({
            "range_m": [a, b],
            "count": int(m.sum()),
            "median_bias_m": round(med, 4),
            "mad_sigma_m": round(mad_sigma, 4),
            "abs_p50_m": round(float(np.quantile(np.abs(res), 0.50)), 4),
            "abs_p90_m": round(float(np.quantile(np.abs(res), 0.90)), 4),
            "abs_p95_m": round(float(np.quantile(np.abs(res), 0.95)), 4),
            "foreground_lt_neg20cm": round(float((res < -0.20).mean()), 4),
            "foreground_lt_neg50cm": round(float((res < -0.50).mean()), 4),
            "passthrough_gt_pos20cm": round(float((res > 0.20).mean()), 4),
            "passthrough_gt_pos50cm": round(float((res > 0.50).mean()), 4),
        })

    # Per-ring stats on the 360-beam jo/world-model representation
    ring_stats = []
    for ri, el_deg in enumerate(RING_ELEVS_DEG):
        s_real = real_360[:, ri * AZ_BINS : (ri + 1) * AZ_BINS]
        s_sim = sim_360[:, ri * AZ_BINS : (ri + 1) * AZ_BINS]
        real_valid = s_real > 0
        sim_valid = s_sim > 0
        both = real_valid & sim_valid
        res = (s_real[both] - s_sim[both]) if both.any() else np.array([0.0])
        med = float(np.median(res))
        ring_stats.append({
            "ring": ri,
            "elevation_deg": float(el_deg),
            "real_fill_rate": round(float(real_valid.mean()), 4),
            "sim_fill_rate": round(float(sim_valid.mean()), 4),
            "dropout_given_sim_hit": round(float((~real_valid & sim_valid).sum() / max(1, sim_valid.sum())), 4),
            "median_bias_m": round(med, 4),
            "mad_sigma_m": round(float(1.4826 * np.median(np.abs(res - med))), 4),
            "abs_p50_m": round(float(np.quantile(np.abs(res), 0.50)), 4),
            "abs_p90_m": round(float(np.quantile(np.abs(res), 0.90)), 4),
            "inlier_20cm": round(float((np.abs(res) < 0.20).mean()), 4),
            "foreground_lt_neg20cm": round(float((res < -0.20).mean()), 4),
            "passthrough_gt_pos20cm": round(float((res > 0.20).mean()), 4),
        })

    # Real gait sway stats from g1_state + level3d
    rpy_deg = np.degrees(st["rpy"])
    gyro_deg_s = np.degrees(st["gyro"])
    gyro_mag = np.linalg.norm(gyro_deg_s, axis=1)
    # Remove DC offset from roll/pitch to get zero-mean sway + static offset separately
    roll_mean, pitch_mean = float(rpy_deg[:, 0].mean()), float(rpy_deg[:, 1].mean())
    roll_std, pitch_std = float(rpy_deg[:, 0].std()), float(rpy_deg[:, 1].std())

    lv_ok = lv["ok"].astype(bool)
    lv_tilt_deg = np.degrees(np.arctan(np.hypot(lv["fit"][lv_ok, 0], lv["fit"][lv_ok, 1])))
    # AR(1) lag-1 correlation at 10 Hz from level3d a, b slopes
    a_deg = np.degrees(np.arctan(lv["a"]))
    b_deg = np.degrees(np.arctan(lv["b"]))
    ar1_a = float(np.corrcoef(a_deg[:-1], a_deg[1:])[0, 1])
    ar1_b = float(np.corrcoef(b_deg[:-1], b_deg[1:])[0, 1])

    # Intensity vs dropout / residual correlation
    low_int = raw_int < 15
    high_int = raw_int >= 30
    int_stats = {
        "low_intensity_lt15_frac": round(float(low_int.mean()), 4),
        "low_int_abs_p90_m": round(float(np.quantile(np.abs(raw_res[low_int]), 0.90)), 4) if low_int.any() else None,
        "high_int_abs_p90_m": round(float(np.quantile(np.abs(raw_res[high_int]), 0.90)), 4) if high_int.any() else None,
    }

    # Save empirical arrays for downstream RealisticLidarSim + MLP benchmark
    np.savez_compressed(
        OUT / "real_walk_360.npz",
        real_360=real_360,
        sim_360=sim_360,
        poses_xyyaw=robot_poses_xyyaw,
        robot_z=robot_z,
        t_lidar=t_frames,
        t_host=trail["t"],
        az_el_hist=az_el_hist,
        ring_elevs_deg=RING_ELEVS_DEG,
        # Empirical residual pool (subsampled 100k for fast sampling)
        emp_r_sim=raw_r_sim[:: max(1, len(raw_r_sim) // 100000)],
        emp_res=raw_res[:: max(1, len(raw_res) // 100000)],
        emp_el=raw_el[:: max(1, len(raw_el) // 100000)],
        emp_az=raw_az[:: max(1, len(raw_az) // 100000)],
        emp_rpy_deg=rpy_deg[::10].astype(np.float32),
        emp_z_m=robot_z.astype(np.float32),
    )

    summary = {
        "frames": F,
        "points_per_frame_median": int(np.median(pts_per_frame)),
        "raw_rays_compared": int(len(raw_res)),
        "overall_raw_residual": {
            "median_bias_m": round(float(np.median(raw_res)), 4),
            "mad_sigma_m": round(float(1.4826 * np.median(np.abs(raw_res - np.median(raw_res)))), 4),
            "abs_p50_m": round(float(np.quantile(np.abs(raw_res), 0.50)), 4),
            "abs_p90_m": round(float(np.quantile(np.abs(raw_res), 0.90)), 4),
            "abs_p95_m": round(float(np.quantile(np.abs(raw_res), 0.95)), 4),
            "inlier_20cm": round(float((np.abs(raw_res) < 0.20).mean()), 4),
            "foreground_lt_neg20cm": round(float((raw_res < -0.20).mean()), 4),
            "passthrough_gt_pos20cm": round(float((raw_res > 0.20).mean()), 4),
        },
        "range_stats": range_stats,
        "ring_360_stats": ring_stats,
        "intensity_stats": int_stats,
        "gait_sway": {
            "roll_mean_deg": round(roll_mean, 3),
            "roll_std_deg": round(roll_std, 3),
            "pitch_mean_deg": round(pitch_mean, 3),
            "pitch_std_deg": round(pitch_std, 3),
            "level3d_tilt_p50_deg": round(float(np.median(lv_tilt_deg)), 3),
            "level3d_tilt_p90_deg": round(float(np.percentile(lv_tilt_deg, 90)), 3),
            "level3d_tilt_max_deg": round(float(lv_tilt_deg.max()), 3),
            "z_mean_m": round(float(robot_z.mean()), 4),
            "z_std_m": round(float(robot_z.std()), 4),
            "ar1_10hz_a": round(ar1_a, 3),
            "ar1_10hz_b": round(ar1_b, 3),
            "gyro_mag_p50_deg_s": round(float(np.median(gyro_mag)), 2),
            "gyro_mag_p90_deg_s": round(float(np.percentile(gyro_mag, 90)), 2),
        },
        "elapsed_s": round(time.perf_counter() - t0, 2),
    }
    return summary


def profile_camera():
    t0 = time.perf_counter()
    cams = sorted(glob.glob(str(BASE / "20261105-214139/camera/*.jpg")))
    state_dt = np.dtype([
        ("t_host", "<f8"), ("tick", "<u4"), ("quat", "<f4", (4,)), ("gyro", "<f4", (3,)),
        ("acc", "<f4", (3,)), ("rpy", "<f4", (3,)), ("q", "<f4", (12,)), ("dq", "<f4", (12,)),
    ])
    st = np.memmap(BASE / "20261105-214139/g1_state.bin", dtype=state_dt, mode="r")
    st_t = st["t_host"]
    gyro_deg_s = np.linalg.norm(np.degrees(st["gyro"]), axis=1)

    luma_means, luma_stds, hi_clip, lo_clip = [], [], [], []
    rgb_means, lap_vars, gyro_at_cam = [], [], []
    vignette_ratios, flat_noise_stds = [], []
    overlay_green_frac = []
    cam_records = []

    for path in cams:
        t_cam = float(os.path.basename(path)[:-4])
        bgr = cv2.imread(path)
        if bgr is None:
            continue
        # Crop bottom 32 px detector caption strip
        rgb = cv2.cvtColor(bgr[:-32, :, :], cv2.COLOR_BGR2RGB)
        # Detect bright saturated green/cyan detector bounding-box overlays if present
        sat_green = (rgb[:, :, 1] > 210) & (rgb[:, :, 0] < 80) & (rgb[:, :, 2] < 80)
        g_frac = float(sat_green.mean())
        overlay_green_frac.append(g_frac)

        gray = cv2.cvtColor(rgb, cv2.COLOR_RGB2GRAY).astype(np.float32)
        luma_means.append(float(gray.mean()))
        luma_stds.append(float(gray.std()))
        hi_clip.append(float((gray >= 250).mean()))
        lo_clip.append(float((gray <= 10).mean()))
        rgb_means.append(rgb.mean(axis=(0, 1)).tolist())

        lap = float(cv2.Laplacian(gray, cv2.CV_32F).var())
        lap_vars.append(lap)

        # Radial vignetting: mean luminance of corner 15% vs center 30%
        H, W = gray.shape
        center = gray[int(0.35 * H) : int(0.65 * H), int(0.35 * W) : int(0.65 * W)].mean()
        corners = np.concatenate([
            gray[: int(0.15 * H), : int(0.15 * W)].ravel(),
            gray[: int(0.15 * H), int(0.85 * W) :].ravel(),
            gray[int(0.85 * H) :, : int(0.15 * W)].ravel(),
            gray[int(0.85 * H) :, int(0.85 * W) :].ravel(),
        ]).mean()
        vignette_ratios.append(float(corners / max(center, 1.0)))

        # Estimate high-frequency sensor/JPEG noise on smooth patches (16x16 blocks with low gradient)
        hp = gray - cv2.GaussianBlur(gray, (5, 5), 1.0)
        gx = cv2.Sobel(gray, cv2.CV_32F, 1, 0, ksize=3)
        gy = cv2.Sobel(gray, cv2.CV_32F, 0, 1, ksize=3)
        smooth_mask = np.hypot(gx, gy) < 15.0
        if smooth_mask.sum() > 500:
            flat_noise_stds.append(float(np.std(hp[smooth_mask])))

        # Match gyro within +-0.08 s of camera timestamp
        k0 = int(np.searchsorted(st_t, t_cam - 0.08))
        k1 = int(np.searchsorted(st_t, t_cam + 0.08))
        g_val = float(gyro_deg_s[k0:k1].mean()) if k1 > k0 else float("nan")
        gyro_at_cam.append(g_val)

        cam_records.append({
            "file": os.path.basename(path),
            "t_host": t_cam,
            "luma_mean": round(luma_means[-1], 2),
            "hi_clip": round(hi_clip[-1], 4),
            "lap_var": round(lap, 2),
            "gyro_deg_s": round(g_val, 2) if math.isfinite(g_val) else None,
            "has_overlay_box": g_frac > 0.002,
        })

    lap_arr = np.asarray(lap_vars)
    gyro_arr = np.asarray(gyro_at_cam)
    valid_g = np.isfinite(gyro_arr)
    # Motion blur correlation: log(lap_var) vs gyro magnitude
    corr_blur_gyro = float(np.corrcoef(np.log1p(lap_arr[valid_g]), gyro_arr[valid_g])[0, 1])

    # Sharpness grouped by gyro speed
    blur_by_gyro = []
    for lo, hi in [(0, 10), (10, 25), (25, 50), (50, 200)]:
        m = valid_g & (gyro_arr >= lo) & (gyro_arr < hi)
        if m.sum() >= 3:
            blur_by_gyro.append({
                "gyro_deg_s_range": [lo, hi],
                "frames": int(m.sum()),
                "lap_var_median": round(float(np.median(lap_arr[m])), 1),
                "lap_var_p25": round(float(np.percentile(lap_arr[m], 25)), 1),
            })

    rgb_arr = np.asarray(rgb_means)
    clean_frames = sum(1 for r in cam_records if not r["has_overlay_box"])

    summary = {
        "total_frames": len(cam_records),
        "clean_no_box_frames": clean_frames,
        "resolution_cropped": [640, 448],
        "luma_mean_p10_p50_p90": [round(float(x), 1) for x in np.quantile(luma_means, [0.1, 0.5, 0.9])],
        "luma_std_p10_p50_p90": [round(float(x), 1) for x in np.quantile(luma_stds, [0.1, 0.5, 0.9])],
        "highlight_clip_frac_p50_p90": [round(float(x), 4) for x in np.quantile(hi_clip, [0.5, 0.9])],
        "shadow_clip_frac_p50_p90": [round(float(x), 4) for x in np.quantile(lo_clip, [0.5, 0.9])],
        "rgb_channel_means": [round(float(x), 1) for x in rgb_arr.mean(axis=0)],
        "rgb_wb_ratio_to_g": [round(float(x), 3) for x in (rgb_arr.mean(axis=0) / rgb_arr[:, 1].mean())],
        "vignette_corner_to_center_p50": round(float(np.median(vignette_ratios)), 3),
        "flat_patch_noise_std_p50": round(float(np.median(flat_noise_stds)), 2),
        "lap_var_p10_p50_p90": [round(float(x), 1) for x in np.quantile(lap_arr, [0.1, 0.5, 0.9])],
        "corr_log_sharpness_vs_gyro": round(corr_blur_gyro, 3),
        "sharpness_by_gyro": blur_by_gyro,
        "elapsed_s": round(time.perf_counter() - t0, 2),
    }
    json.dump(cam_records, open(OUT / "camera_frame_records.json", "w"), indent=2)
    return summary


def summarize_from_saved_lidar():
    d = np.load(OUT / "real_walk_360.npz")
    real_360, sim_360 = d["real_360"], d["sim_360"]
    raw_r_sim, raw_res = d["emp_r_sim"], d["emp_res"]
    robot_z, rpy_deg = d["emp_z_m"], d["emp_rpy_deg"]
    lv = np.load(BASE / "build-level2/level3d.npz")
    lv_ok = lv["ok"].astype(bool)
    lv_tilt_deg = np.degrees(np.arctan(np.hypot(lv["fit"][lv_ok, 0], lv["fit"][lv_ok, 1])))
    a_deg, b_deg = np.degrees(np.arctan(lv["a"])), np.degrees(np.arctan(lv["b"]))

    range_edges = [0.35, 1.5, 3.0, 5.0, 8.0, 15.0]
    range_stats = []
    for a, b in zip(range_edges[:-1], range_edges[1:]):
        m = (raw_r_sim >= a) & (raw_r_sim < b)
        if m.sum() < 100:
            continue
        res = raw_res[m]
        med = float(np.median(res))
        range_stats.append({
            "range_m": [a, b],
            "count": int(m.sum()),
            "median_bias_m": round(med, 4),
            "mad_sigma_m": round(float(1.4826 * np.median(np.abs(res - med))), 4),
            "abs_p50_m": round(float(np.quantile(np.abs(res), 0.50)), 4),
            "abs_p90_m": round(float(np.quantile(np.abs(res), 0.90)), 4),
            "abs_p95_m": round(float(np.quantile(np.abs(res), 0.95)), 4),
            "foreground_lt_neg20cm": round(float((res < -0.20).mean()), 4),
            "foreground_lt_neg50cm": round(float((res < -0.50).mean()), 4),
            "passthrough_gt_pos20cm": round(float((res > 0.20).mean()), 4),
            "passthrough_gt_pos50cm": round(float((res > 0.50).mean()), 4),
        })

    ring_stats = []
    for ri, el_deg in enumerate(RING_ELEVS_DEG):
        s_real = real_360[:, ri * AZ_BINS : (ri + 1) * AZ_BINS]
        s_sim = sim_360[:, ri * AZ_BINS : (ri + 1) * AZ_BINS]
        rv, sv = s_real > 0, s_sim > 0
        both = rv & sv
        res = (s_real[both] - s_sim[both]) if both.any() else np.array([0.0])
        med = float(np.median(res))
        ring_stats.append({
            "ring": ri,
            "elevation_deg": float(el_deg),
            "real_fill_rate": round(float(rv.mean()), 4),
            "sim_fill_rate": round(float(sv.mean()), 4),
            "dropout_given_sim_hit": round(float((~rv & sv).sum() / max(1, sv.sum())), 4),
            "median_bias_m": round(med, 4),
            "mad_sigma_m": round(float(1.4826 * np.median(np.abs(res - med))), 4),
            "abs_p50_m": round(float(np.quantile(np.abs(res), 0.50)), 4),
            "abs_p90_m": round(float(np.quantile(np.abs(res), 0.90)), 4),
            "inlier_20cm": round(float((np.abs(res) < 0.20).mean()), 4),
            "foreground_lt_neg20cm": round(float((res < -0.20).mean()), 4),
            "passthrough_gt_pos20cm": round(float((res > 0.20).mean()), 4),
        })

    return {
        "frames": int(len(real_360)),
        "overall_raw_residual": {
            "median_bias_m": round(float(np.median(raw_res)), 4),
            "mad_sigma_m": round(float(1.4826 * np.median(np.abs(raw_res - np.median(raw_res)))), 4),
            "abs_p50_m": round(float(np.quantile(np.abs(raw_res), 0.50)), 4),
            "abs_p90_m": round(float(np.quantile(np.abs(raw_res), 0.90)), 4),
            "abs_p95_m": round(float(np.quantile(np.abs(raw_res), 0.95)), 4),
            "inlier_20cm": round(float((np.abs(raw_res) < 0.20).mean()), 4),
            "foreground_lt_neg20cm": round(float((raw_res < -0.20).mean()), 4),
            "passthrough_gt_pos20cm": round(float((raw_res > 0.20).mean()), 4),
        },
        "range_stats": range_stats,
        "ring_360_stats": ring_stats,
        "gait_sway": {
            "roll_mean_deg": round(float(rpy_deg[:, 0].mean()), 3),
            "roll_std_deg": round(float(rpy_deg[:, 0].std()), 3),
            "pitch_mean_deg": round(float(rpy_deg[:, 1].mean()), 3),
            "pitch_std_deg": round(float(rpy_deg[:, 1].std()), 3),
            "level3d_tilt_p50_deg": round(float(np.median(lv_tilt_deg)), 3),
            "level3d_tilt_p90_deg": round(float(np.percentile(lv_tilt_deg, 90)), 3),
            "level3d_tilt_max_deg": round(float(lv_tilt_deg.max()), 3),
            "z_mean_m": round(float(robot_z.mean()), 4),
            "z_std_m": round(float(robot_z.std()), 4),
            "ar1_10hz_a": round(float(np.corrcoef(a_deg[:-1], a_deg[1:])[0, 1]), 3),
            "ar1_10hz_b": round(float(np.corrcoef(b_deg[:-1], b_deg[1:])[0, 1]), 3),
        },
    }


def main():
    import sys
    if "--reuse-lidar" in sys.argv and (OUT / "real_walk_360.npz").exists():
        lidar_summary = summarize_from_saved_lidar()
    else:
        lidar_summary = profile_lidar()
    cam_summary = profile_camera()
    report = {"lidar": lidar_summary, "camera": cam_summary}
    json.dump(report, open(OUT / "sensor_profile.json", "w"), indent=2)
    print(json.dumps(report, indent=2))


if __name__ == "__main__":
    main()
