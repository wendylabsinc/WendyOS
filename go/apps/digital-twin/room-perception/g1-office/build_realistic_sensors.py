#!/usr/bin/env python3
"""Build data-calibrated RealisticLidarSim, colorized office MuJoCo scene, and RealisticCameraSim.

Inputs (from profile_sensors.py on 5090):
  - /home/wendy/g1-sensor-realism-20261206/outputs/real_walk_360.npz
  - /home/wendy/g1-sensor-realism-20261206/outputs/sensor_profile.json
  - /home/wendy/g1-sensor-realism-20261206/scene-c3-close2/office.xml + boxes.npy
  - /home/wendy/g1-sensor-realism-20261206/20261105-214139/camera/*.jpg

Outputs:
  - /home/wendy/g1-sensor-realism-20261206/outputs/realistic_lidar_model.npz
  - /home/wendy/g1-sensor-realism-20261206/outputs/office_colored.xml
  - /home/wendy/g1-sensor-realism-20261206/outputs/realism_validation.json
  - /home/wendy/g1-sensor-realism-20261206/outputs/lidar_realism_diagnostics.png
  - /home/wendy/g1-sensor-realism-20261206/outputs/camera_realism_comparison.png
"""

from __future__ import annotations

import glob
import json
import math
import os
import time
import xml.etree.ElementTree as ET
from pathlib import Path

os.environ.setdefault("MUJOCO_GL", "egl")

import cv2
import matplotlib
matplotlib.use("Agg")
import matplotlib.pyplot as plt
import mujoco
import numpy as np

BASE = Path("/home/wendy/g1-sensor-realism-20261206")
OUT = BASE / "outputs"
OUT.mkdir(parents=True, exist_ok=True)

RING_ELEVS_DEG = np.array([-30.0, -15.0, 0.0, 15.0, 30.0], dtype=np.float64)
AZ_BINS = 72
MOUNT_UP_L = np.array([0.378, 0.006, -0.926], dtype=np.float64)


def make_360_beam_dirs_robot() -> np.ndarray:
    az = np.arange(AZ_BINS, dtype=np.float64) * (2.0 * np.pi / AZ_BINS) - np.pi
    dirs = []
    for el_deg in RING_ELEVS_DEG:
        el = math.radians(el_deg)
        ce, se = math.cos(el), math.sin(el)
        d = np.stack([ce * np.cos(az), ce * np.sin(az), np.full_like(az, se)], axis=1)
        dirs.append(d)
    return np.concatenate(dirs, axis=0)


DIRS_360 = make_360_beam_dirs_robot()


def euler_xyz_matrix(roll: float, pitch: float, yaw: float) -> np.ndarray:
    cr, sr = math.cos(roll), math.sin(roll)
    cp, sp = math.cos(pitch), math.sin(pitch)
    cy, sy = math.cos(yaw), math.sin(yaw)
    return np.array([
        [cy * cp, cy * sp * sr - sy * cr, cy * sp * cr + sy * sr],
        [sy * cp, sy * sp * sr + cy * cr, sy * sp * cr - cy * sr],
        [-sp, cp * sr, cp * cr],
    ], dtype=np.float64)


def lidar_features_36(observed: np.ndarray, expected: np.ndarray) -> np.ndarray:
    """Exact 36-feature residual vector from jo/world-model `lidar_scorer.py` & `wendy_learning/features.py`."""
    expected = np.atleast_2d(expected)
    valid = observed > 0
    if valid.sum() < 12:
        return np.zeros((len(expected), 36), dtype=np.float32)
    residual = expected[:, valid] - observed[valid]
    absolute = np.abs(residual)
    cols = []
    cols.append(np.full(len(expected), valid.mean()))
    cols.append((expected[:, valid] == 0).mean(axis=1))
    for q in (0.1, 0.25, 0.5, 0.75, 0.9, 0.95):
        cols.append(np.quantile(absolute, q, axis=1))
    for cap in (0.1, 0.25, 0.5, 1.0, 2.0):
        cols.append(np.minimum(absolute, cap).mean(axis=1))
    for threshold in (0.05, 0.1, 0.2, 0.4, 0.8):
        cols.append((absolute < threshold).mean(axis=1))
    cols.append((residual > 0.2).mean(axis=1))
    cols.append((residual < -0.2).mean(axis=1))
    for ring in range(5):
        rmask = valid & ((np.arange(360) // 72) == ring)
        if rmask.any():
            diff = np.abs(expected[:, rmask] - observed[rmask])
            cols.append(np.full(len(expected), rmask.sum() / 72.0))
            cols.append(np.minimum(diff, 1.0).mean(axis=1))
            cols.append((diff < 0.2).mean(axis=1))
        else:
            cols.append(np.zeros(len(expected)))
            cols.append(np.ones(len(expected)))
            cols.append(np.zeros(len(expected)))
    cols.append(np.full(len(expected), observed[valid].mean()))
    return np.array(cols, dtype=np.float32).T


def fit_realistic_lidar_model() -> dict:
    """Fit per-(ring, azimuth) Mid-360 return probability + range-conditioned empirical residuals + sway."""
    d = np.load(OUT / "real_walk_360.npz")
    real_360 = d["real_360"]  # (1118, 360)
    sim_360 = d["sim_360"]    # (1118, 360)
    emp_r_sim = d["emp_r_sim"]
    emp_res = d["emp_res"]
    emp_rpy = d["emp_rpy_deg"]
    emp_z = d["emp_z_m"]

    # 1. Exact per-beam return probability p(real > 0 | sim > 0) for each of the 360 beams (5 rings x 72 az)
    #    Captures the exact upside-down 22-deg tilted Mid-360 FOV asymmetry!
    rv = real_360 > 0
    sv = sim_360 > 0
    hits = (rv & sv).sum(axis=0).astype(np.float64)
    opps = sv.sum(axis=0).astype(np.float64)
    # Smooth slightly with circular 3-bin window within each ring to avoid single-bin noise
    p_valid = np.zeros(360, dtype=np.float32)
    for r in range(5):
        h = hits[r * 72 : (r + 1) * 72]
        o = opps[r * 72 : (r + 1) * 72]
        h_s = np.roll(h, -1) + 2.0 * h + np.roll(h, 1)
        o_s = np.roll(o, -1) + 2.0 * o + np.roll(o, 1)
        p_valid[r * 72 : (r + 1) * 72] = np.where(o_s > 4, h_s / o_s, 0.0)

    # Also compute per-frame correlated dropout scale (some poses/angles have slightly more/less fill)
    frame_fill_ratio = rv.sum(axis=1) / np.maximum(1.0, (sv * p_valid[None, :]).sum(axis=1))
    fill_scale_std = float(np.clip(np.std(frame_fill_ratio), 0.02, 0.25))

    # 2. Range-binned empirical residual banks (so sampling preserves exact bias, heavy tails, asymmetry!)
    range_edges = np.array([0.35, 1.5, 3.0, 5.0, 15.0], dtype=np.float32)
    res_pools = {}
    for bi in range(len(range_edges) - 1):
        m = (emp_r_sim >= range_edges[bi]) & (emp_r_sim < range_edges[bi + 1])
        pool = emp_res[m].astype(np.float32)
        if len(pool) > 20000:
            pool = pool[:: len(pool) // 20000]
        res_pools[f"res_bin_{bi}"] = pool

    # 3. Also store per-ring 360-beam residual pools (computed on the actual 360-beam projected bins)
    ring_pools = {}
    for ri in range(5):
        s_r = real_360[:, ri * 72 : (ri + 1) * 72]
        s_s = sim_360[:, ri * 72 : (ri + 1) * 72]
        both = (s_r > 0) & (s_s > 0)
        pool = (s_r[both] - s_s[both]).astype(np.float32)
        ring_pools[f"ring_res_{ri}"] = pool if len(pool) > 20 else np.array([0.0], dtype=np.float32)

    # 4. Real sway stats
    roll_mean, roll_std = float(emp_rpy[:, 0].mean()), float(emp_rpy[:, 0].std())
    pitch_mean, pitch_std = float(emp_rpy[:, 1].mean()), float(emp_rpy[:, 1].std())
    z_mean, z_std = float(emp_z.mean()), float(emp_z.std())

    np.savez_compressed(
        OUT / "realistic_lidar_model.npz",
        p_valid=p_valid,
        fill_scale_std=np.float32(fill_scale_std),
        range_edges=range_edges,
        roll_mean_deg=np.float32(roll_mean),
        roll_std_deg=np.float32(roll_std),
        pitch_mean_deg=np.float32(pitch_mean),
        pitch_std_deg=np.float32(pitch_std),
        z_mean_m=np.float32(z_mean),
        z_std_m=np.float32(z_std),
        **res_pools,
        **ring_pools,
    )
    print(f"[RealisticLidarModel] Saved: ring mean p_valid = {[round(float(p_valid[r*72:(r+1)*72].mean()), 3) for r in range(5)]}", flush=True)
    return {
        "ring_mean_p_valid": [round(float(p_valid[r * 72 : (r + 1) * 72].mean()), 4) for r in range(5)],
        "fill_scale_std": round(fill_scale_std, 4),
    }


class RealisticLidarSim:
    """Data-calibrated Unitree G1 Mid-360 LiDAR simulator in MuJoCo."""

    def __init__(self, xml_path: str | Path, model_npz: str | Path):
        self.mj_model = mujoco.MjModel.from_xml_path(str(xml_path))
        self.mj_data = mujoco.MjData(self.mj_model)
        mujoco.mj_forward(self.mj_model, self.mj_data)
        cal = np.load(model_npz)
        self.p_valid = cal["p_valid"].astype(np.float64)
        self.fill_scale_std = float(cal["fill_scale_std"])
        self.range_edges = cal["range_edges"].astype(np.float64)
        self.res_bins = [cal[f"res_bin_{i}"].astype(np.float64) for i in range(len(self.range_edges) - 1)]
        self.ring_res = [cal[f"ring_res_{i}"].astype(np.float64) for i in range(5)]
        self.roll_mean = float(cal["roll_mean_deg"])
        self.roll_std = float(cal["roll_std_deg"])
        self.pitch_mean = float(cal["pitch_mean_deg"])
        self.pitch_std = float(cal["pitch_std_deg"])
        self.z_mean = float(cal["z_mean_m"])
        self.z_std = float(cal["z_std_m"])
        self._geomid = np.empty(360, dtype=np.int32)
        self._dist = np.empty(360, dtype=np.float64)

    def cast_ideal(self, x: float, y: float, yaw: float, z: float | None = None,
                   roll_deg: float = 0.0, pitch_deg: float = 0.0) -> np.ndarray:
        origin = np.array([x, y, self.z_mean if z is None else z], dtype=np.float64)
        R = euler_xyz_matrix(math.radians(roll_deg), math.radians(pitch_deg), yaw)
        dirs_w = DIRS_360 @ R.T
        mujoco.mj_multiRay(self.mj_model, self.mj_data, origin, dirs_w.reshape(-1), None, 1, -1,
                           self._geomid, self._dist, None, 360, 15.0)
        return np.where((self._dist > 0.35) & (self._dist < 15.0), self._dist, 0.0).astype(np.float32)

    def sample_stock_sim(self, x: float, y: float, yaw: float, rng: np.random.Generator, profile: str) -> np.ndarray:
        """Reproduces jo/world-model `lidar_scorer.py` corrupt() behavior on the office map."""
        scan = self.cast_ideal(x, y, yaw)
        if profile != "clean":
            valid = scan > 0
            scan[valid] = np.maximum(0.05, scan[valid] + rng.normal(0.0, 0.03, valid.sum()))
            scan[rng.random(len(scan)) < 0.12] = 0.0
        if profile == "foreground":
            angle = rng.uniform(-np.pi, np.pi)
            width = rng.uniform(0.3, 1.3)
            az = (np.arange(360) % 72) * (2.0 * np.pi / 72.0) - np.pi
            diff = (az - angle + np.pi) % (2.0 * np.pi) - np.pi
            blocked = (np.abs(diff) < width / 2.0) & (scan > 0)
            scan[blocked] = np.minimum(scan[blocked], rng.uniform(0.4, 1.5))
        return scan.astype(np.float32)

    def sample_realistic(self, x: float, y: float, yaw: float, rng: np.random.Generator,
                         add_clutter_prob: float = 0.35) -> np.ndarray:
        """Realistic G1 Mid-360 scan: real gait sway + upside-down 22-deg FOV mask + empirical heavy-tail noise."""
        # 1. Sample real gait roll/pitch/z sway (uncorrected residual tilt around level)
        roll_deg = float(rng.normal(0.0, self.roll_std))
        pitch_deg = float(rng.normal(0.0, self.pitch_std))
        z_m = float(np.clip(rng.normal(self.z_mean, self.z_std), self.z_mean - 0.10, self.z_mean + 0.10))
        scan = self.cast_ideal(x, y, yaw, z=z_m, roll_deg=roll_deg, pitch_deg=pitch_deg)

        # 2. Apply empirical per-(ring, az) Mid-360 visibility + correlated frame fill fluctuation
        valid = scan > 0
        frame_scale = float(np.clip(rng.normal(1.0, self.fill_scale_std), 0.70, 1.25))
        keep_prob = np.clip(self.p_valid * frame_scale, 0.0, 0.995)
        # Spatially correlated azimuth dropout bursts (e.g. glass panels or grazing surfaces)
        u = rng.random(360)
        # Mild circular smoothing on uniform draws creates realistic contiguous missing arcs
        u_corr = np.empty(360, dtype=np.float64)
        for r in range(5):
            ur = u[r * 72 : (r + 1) * 72]
            u_corr[r * 72 : (r + 1) * 72] = 0.65 * ur + 0.35 * np.roll(ur, 1)
        keep = valid & (u_corr < keep_prob)
        out = np.zeros(360, dtype=np.float32)

        # 3. Apply range- & ring-conditioned empirical residuals (preserves real bias + heavy tails!)
        for ri in range(5):
            sl = slice(ri * 72, (ri + 1) * 72)
            m = keep[sl]
            if not m.any():
                continue
            r_vals = scan[sl][m]
            # Blend 50% range-conditioned empirical residual + 50% ring-specific empirical residual
            res = np.empty_like(r_vals, dtype=np.float64)
            ring_pool = self.ring_res[ri]
            for idx, rv in enumerate(r_vals):
                if rng.random() < 0.55 and len(ring_pool) > 50:
                    res[idx] = ring_pool[rng.integers(len(ring_pool))]
                else:
                    bi = int(np.clip(np.searchsorted(self.range_edges, rv) - 1, 0, len(self.res_bins) - 1))
                    pool = self.res_bins[bi]
                    res[idx] = pool[rng.integers(len(pool))]
            noisy = np.clip(r_vals + res, 0.35, 15.0)
            out[sl][m] = noisy.astype(np.float32)

        # 4. Occasional dynamic foreground occluder (person / moved chair in a localized angular wedge)
        if rng.random() < add_clutter_prob:
            angle = rng.uniform(-np.pi, np.pi)
            width = rng.uniform(0.25, 0.95)
            az = (np.arange(360) % 72) * (2.0 * np.pi / 72.0) - np.pi
            diff = (az - angle + np.pi) % (2.0 * np.pi) - np.pi
            ring_ids = np.arange(360) // 72
            # People mostly occlude rings 0, 1, 2 (-30, -15, 0 deg)
            blocked = (np.abs(diff) < width / 2.0) & (ring_ids <= 2) & (out > 0)
            occ_dist = rng.uniform(0.55, 2.2)
            out[blocked] = np.minimum(out[blocked], occ_dist + rng.normal(0.0, 0.05, blocked.sum())).astype(np.float32)

        return out


def validate_lidar_realism() -> dict:
    """Compare the 36-feature distribution of Real Mid-360 vs Stock Sim vs RealisticLidarSim."""
    d = np.load(OUT / "real_walk_360.npz")
    real_360 = d["real_360"]
    sim_360 = d["sim_360"]
    poses = d["poses_xyyaw"]

    sim = RealisticLidarSim(BASE / "scene-c3-close2/office.xml", OUT / "realistic_lidar_model.npz")
    rng = np.random.default_rng(42)

    F = len(poses)
    stock_360 = np.zeros_like(real_360)
    real_sim_360 = np.zeros_like(real_360)
    profiles = ("clean", "noise", "foreground")

    for f in range(F):
        x, y, yaw = map(float, poses[f])
        stock_360[f] = sim.sample_stock_sim(x, y, yaw, rng, profiles[f % len(profiles)])
        real_sim_360[f] = sim.sample_realistic(x, y, yaw, rng, add_clutter_prob=0.25)

    # Compute the 36 localization features at the TRUE pose (self-match features!) for all 3 scan sources
    f_real = np.vstack([lidar_features_36(real_360[i], sim_360[i]) for i in range(F)])
    f_stock = np.vstack([lidar_features_36(stock_360[i], sim_360[i]) for i in range(F)])
    f_rsim = np.vstack([lidar_features_36(real_sim_360[i], sim_360[i]) for i in range(F)])

    # Compute standardized feature gap (Cohen's d / Wasserstein-1 normalized by real std)
    real_mean = f_real.mean(axis=0)
    real_std = np.maximum(f_real.std(axis=0), 1e-4)
    stock_gap = np.abs(f_stock.mean(axis=0) - real_mean) / real_std
    rsim_gap = np.abs(f_rsim.mean(axis=0) - real_mean) / real_std

    # Wasserstein-1 (1D Earth Mover's Distance) across each of the 36 features
    from scipy.stats import wasserstein_distance
    w1_stock = [wasserstein_distance(f_real[:, j], f_stock[:, j]) / real_std[j] for j in range(36)]
    w1_rsim = [wasserstein_distance(f_real[:, j], f_rsim[:, j]) / real_std[j] for j in range(36)]

    # Diagnostic figure: per-ring fill rate, residual CDF, and 36-feature Wasserstein gap
    fig, axes = plt.subplots(1, 3, figsize=(15, 4.5), dpi=140)

    # Panel 1: Per-ring fill rate
    rings = np.arange(5)
    real_fill = [(real_360[:, r * 72 : (r + 1) * 72] > 0).mean() for r in rings]
    stock_fill = [(stock_360[:, r * 72 : (r + 1) * 72] > 0).mean() for r in rings]
    rsim_fill = [(real_sim_360[:, r * 72 : (r + 1) * 72] > 0).mean() for r in rings]
    w = 0.26
    axes[0].bar(rings - w, stock_fill, width=w, label="Stock Sim (jo/world-model)", color="#d95f02")
    axes[0].bar(rings, real_fill, width=w, label="Real G1 Mid-360", color="#1b9e77")
    axes[0].bar(rings + w, rsim_fill, width=w, label="RealisticLidarSim (ours)", color="#7570b3")
    axes[0].set_xticks(rings)
    axes[0].set_xticklabels(["-30°", "-15°", "0°", "+15°", "+30°"])
    axes[0].set_ylabel("Valid Beam Fill Rate")
    axes[0].set_title("Per-Ring Mid-360 Fill Rate (360-Beam Grid)")
    axes[0].legend(fontsize=8)
    axes[0].grid(axis="y", alpha=0.3)

    # Panel 2: Signed residual distribution (real vs stock vs realistic)
    def get_res(scans):
        m = (scans > 0) & (sim_360 > 0)
        return scans[m] - sim_360[m]
    bins = np.linspace(-1.0, 1.0, 81)
    axes[1].hist(get_res(stock_360), bins=bins, density=True, histtype="step", lw=2, color="#d95f02", label="Stock Sim")
    axes[1].hist(get_res(real_360), bins=bins, density=True, histtype="step", lw=2.5, color="#1b9e77", label="Real G1 Mid-360")
    axes[1].hist(get_res(real_sim_360), bins=bins, density=True, histtype="step", lw=2, ls="--", color="#7570b3", label="RealisticLidarSim")
    axes[1].set_xlabel("Range Residual: observed − expected (m)")
    axes[1].set_ylabel("Density")
    axes[1].set_title("Signed Range Residual Distribution")
    axes[1].legend(fontsize=8)
    axes[1].grid(alpha=0.3)

    # Panel 3: Normalized Wasserstein-1 distance across all 36 localization features
    idx = np.arange(36)
    axes[2].bar(idx - 0.2, w1_stock, width=0.4, color="#d95f02", alpha=0.85, label=f"Stock Sim (mean={np.mean(w1_stock):.2f}σ)")
    axes[2].bar(idx + 0.2, w1_rsim, width=0.4, color="#7570b3", alpha=0.85, label=f"RealisticLidarSim (mean={np.mean(w1_rsim):.2f}σ)")
    axes[2].set_xlabel("Localization Feature Index (0..35)")
    axes[2].set_ylabel("Normalized Wasserstein-1 Distance (σ)")
    axes[2].set_title("Sim-to-Real Distribution Gap (36 Features)")
    axes[2].legend(fontsize=8)
    axes[2].grid(axis="y", alpha=0.3)

    plt.tight_layout()
    plt.savefig(OUT / "lidar_realism_diagnostics.png")
    plt.close(fig)

    return {
        "mean_std_gap_stock": round(float(stock_gap.mean()), 3),
        "mean_std_gap_realistic": round(float(rsim_gap.mean()), 3),
        "mean_w1_sigma_stock": round(float(np.mean(w1_stock)), 3),
        "mean_w1_sigma_realistic": round(float(np.mean(w1_rsim)), 3),
        "w1_reduction_pct": round(100.0 * (1.0 - np.mean(w1_rsim) / max(np.mean(w1_stock), 1e-6)), 1),
        "ring_fill_real": [round(float(x), 3) for x in real_fill],
        "ring_fill_stock": [round(float(x), 3) for x in stock_fill],
        "ring_fill_realistic": [round(float(x), 3) for x in rsim_fill],
    }


def robot_axes_in_lidar(fwd: np.ndarray):
    z = MOUNT_UP_L / np.linalg.norm(MOUNT_UP_L)
    x = fwd - (fwd @ z) * z
    x /= np.linalg.norm(x)
    return x, np.cross(z, x), z


def cam_in_l(fwd: np.ndarray, pitch_deg: float = 26.0, yaw_deg: float = -4.0, roll_deg: float = 0.0,
             off_fwd: float = 0.057, off_down: float = 0.0):
    """Calibrated head camera pose in LiDAR frame L (from g1-office-3d README: 26 deg down, 4 deg right, 5.7 cm ahead)."""
    xr, yr, zr = robot_axes_in_lidar(fwd)
    pitch, yaw, roll = map(math.radians, (pitch_deg, yaw_deg, roll_deg))
    cy, sy = math.cos(yaw), math.sin(yaw)
    f0 = cy * xr + sy * yr
    left = -sy * xr + cy * yr
    cp, sp = math.cos(pitch), math.sin(pitch)
    zc = cp * f0 - sp * zr   # optical axis (+Z camera)
    xc = -left               # image right (+X camera)
    yc = np.cross(zc, xc)    # image down (+Y camera)
    cr, sr = math.cos(roll), math.sin(roll)
    xc, yc = cr * xc + sr * yc, -sr * xc + cr * yc
    return np.stack([xc, yc, zc], axis=1), off_fwd * xr - off_down * zr


def colorize_office_mujoco() -> dict:
    """Back-project real RGB from the 258 posed walk frames onto the 5,334 boxes of office.xml."""
    t0 = time.perf_counter()
    meta = json.load(open(BASE / "20261105-214139/meta.json"))
    fwd = np.asarray(meta["mapper_at_start"]["forward_l"], dtype=np.float64)
    poses3d = np.load(BASE / "build-level2/poses3d.npy").copy()
    lv = np.load(BASE / "build-level2/level3d.npz")
    trail = np.load(BASE / "build-level2/trail.npy")
    poses3d[:, 2, 3] -= float(lv["floor_z"])
    t_frames = trail["t"]

    Rc, tc = cam_in_l(fwd, pitch_deg=26.0, yaw_deg=-4.0, roll_deg=0.0, off_fwd=0.057, off_down=0.0)
    # RealSense D435i at 640x480: typical f ~ 605 px (HFOV ~56 deg, VFOV ~43 deg)
    W_full, H_full = 640, 480
    f_px = 605.0

    m = mujoco.MjModel.from_xml_path(str(BASE / "scene-c3-close2/office.xml"))
    d = mujoco.MjData(m)
    mujoco.mj_forward(m, d)

    # Render a sparse grid of rays per real camera frame to assign real RGB to hit MuJoCo geoms!
    cams = sorted(glob.glob(str(BASE / "20261105-214139/camera/*.jpg")))
    cam_recs = json.load(open(OUT / "camera_frame_records.json"))
    sharp_map = {r["file"]: r["lap_var"] for r in cam_recs}

    # Subsample 80 x 56 pixel grid (every 8th pixel, excluding bottom 32 px caption bar)
    us = np.arange(4, W_full, 8, dtype=np.float64)
    vs = np.arange(4, H_full - 32, 8, dtype=np.float64)
    uu, vv = np.meshgrid(us, vs)
    uu_f, vv_f = uu.ravel(), vv.ravel()
    dirs_c = np.stack([(uu_f - W_full / 2.0) / f_px, (vv_f - H_full / 2.0) / f_px, np.ones_like(uu_f)], axis=1)
    dirs_c /= np.linalg.norm(dirs_c, axis=1, keepdims=True)
    n_rays = len(dirs_c)
    geomid = np.empty(n_rays, dtype=np.int32)
    dist = np.empty(n_rays, dtype=np.float64)

    # Accumulate RGB samples per geom (sum + count; use sharp frames lap_var >= 35 for crisp colors)
    rgb_sum = np.zeros((m.ngeom, 3), dtype=np.float64)
    rgb_cnt = np.zeros(m.ngeom, dtype=np.int64)
    used_frames = 0

    for path in cams:
        fname = os.path.basename(path)
        if sharp_map.get(fname, 0.0) < 30.0:
            continue
        t_cam = float(fname[:-4]) + 0.10  # 0.1 s calibrated camera lag
        k = int(np.clip(np.searchsorted(t_frames, t_cam), 1, len(t_frames) - 1))
        k = k if abs(t_frames[k] - t_cam) < abs(t_frames[k - 1] - t_cam) else k - 1
        if abs(t_frames[k] - t_cam) > 0.20:
            continue
        bgr = cv2.imread(path)
        if bgr is None:
            continue
        rgb_img = cv2.cvtColor(bgr, cv2.COLOR_BGR2RGB).astype(np.float64) / 255.0

        T = poses3d[k]
        R_wl, t_wl = T[:3, :3], T[:3, 3]
        cam_pos_w = R_wl @ tc + t_wl
        R_wc = R_wl @ Rc
        dirs_w = dirs_c @ R_wc.T

        mujoco.mj_multiRay(m, d, cam_pos_w, dirs_w.reshape(-1), None, 1, -1, geomid, dist, None, n_rays, 8.0)
        hit = (geomid >= 0) & (dist > 0.35) & (dist < 6.5)
        if not hit.any():
            continue
        px_u = uu_f[hit].astype(np.int32)
        px_v = vv_f[hit].astype(np.int32)
        cols = rgb_img[px_v, px_u]  # (K, 3)
        gids = geomid[hit]
        for c in range(3):
            np.add.at(rgb_sum[:, c], gids, cols[:, c])
        np.add.at(rgb_cnt, gids, 1)
        used_frames += 1

    # Compute mean RGB per observed geom, fill unobserved geoms from nearest observed geom by 3D center
    observed = rgb_cnt > 0
    geom_rgb = np.zeros((m.ngeom, 3), dtype=np.float64)
    geom_rgb[observed] = rgb_sum[observed] / rgb_cnt[observed, None]

    # Floor (geom 0): use median warm wood floor color from observed floor hits
    floor_rgb = geom_rgb[0] if observed[0] else np.array([0.48, 0.42, 0.36])

    # Nearest-neighbor fill for unobserved box geoms (1..ngeom-1)
    from scipy.spatial import cKDTree
    obs_boxes = np.flatnonzero(observed[1:]) + 1
    unobs_boxes = np.flatnonzero(~observed[1:]) + 1
    if len(obs_boxes) > 0 and len(unobs_boxes) > 0:
        tree = cKDTree(m.geom_pos[obs_boxes])
        _, nn = tree.query(m.geom_pos[unobs_boxes], k=min(5, len(obs_boxes)))
        if nn.ndim == 1:
            geom_rgb[unobs_boxes] = geom_rgb[obs_boxes[nn]]
        else:
            geom_rgb[unobs_boxes] = geom_rgb[obs_boxes[nn]].mean(axis=1)

    # Write office_colored.xml with realistic warm/neutral office lighting + offscreen size 640x480
    tree_xml = ET.parse(BASE / "scene-c3-close2/office.xml")
    root = tree_xml.getroot()
    # Ensure visual offscreen buffer >= 640x480
    visual = root.find("visual")
    if visual is None:
        visual = ET.SubElement(root, "visual")
    glob_el = visual.find("global")
    if glob_el is None:
        glob_el = ET.SubElement(visual, "global")
    glob_el.set("offwidth", "640")
    glob_el.set("offheight", "480")

    wb = root.find("worldbody")
    # Remove any old lights and add realistic ceiling office lights
    for lt in list(wb.findall("light")):
        wb.remove(lt)
    ET.SubElement(wb, "light", pos="0 0 3.0", dir="0 0 -1", diffuse="0.72 0.70 0.67", ambient="0.34 0.34 0.35", specular="0.15 0.15 0.15")
    ET.SubElement(wb, "light", pos="-4 -2 2.8", dir="0 0 -1", diffuse="0.45 0.48 0.52", ambient="0.15 0.15 0.15", specular="0.10 0.10 0.10")

    # Apply per-geom RGB colors
    geoms = wb.findall("geom")
    for idx, g_el in enumerate(geoms):
        if idx >= m.ngeom:
            break
        col = floor_rgb if idx == 0 else geom_rgb[idx]
        col = np.clip(col, 0.04, 0.96)
        g_el.set("rgba", f"{col[0]:.3f} {col[1]:.3f} {col[2]:.3f} 1")

    # Add a movable camera site/body we can position cleanly via cam_pos/cam_mat
    ET.SubElement(wb, "camera", name="head_cam", pos="0 0 1.2", fovy="43.0")
    out_xml = OUT / "office_colored.xml"
    tree_xml.write(out_xml)

    # Also write a copy of stock flat office.xml with the head_cam + 640x480 offscreen buffer for apples-to-apples compare
    tree_flat = ET.parse(BASE / "scene-c3-close2/office.xml")
    r_flat = tree_flat.getroot()
    v_flat = r_flat.find("visual")
    if v_flat is None:
        v_flat = ET.SubElement(r_flat, "visual")
    g_flat = v_flat.find("global")
    if g_flat is None:
        g_flat = ET.SubElement(v_flat, "global")
    g_flat.set("offwidth", "640")
    g_flat.set("offheight", "480")
    ET.SubElement(r_flat.find("worldbody"), "camera", name="head_cam", pos="0 0 1.2", fovy="43.0")
    tree_flat.write(OUT / "office_flat_cam.xml")

    print(f"[ColorizeOffice] Used {used_frames} sharp frames; colored {len(obs_boxes)}/{m.ngeom-1} boxes directly ({100*len(obs_boxes)/(m.ngeom-1):.1f}%), floor RGB={floor_rgb.round(3)} in {time.perf_counter()-t0:.1f}s", flush=True)
    return {
        "used_frames": used_frames,
        "directly_colored_boxes": int(len(obs_boxes)),
        "total_boxes": int(m.ngeom - 1),
        "direct_coverage_pct": round(100.0 * len(obs_boxes) / (m.ngeom - 1), 1),
        "floor_rgb": [round(float(x), 3) for x in floor_rgb],
    }


def apply_realistic_realsense_optics(rgb: np.ndarray, gyro_deg_s: float, rng: np.random.Generator,
                                     target_luma_mean: float = 113.4) -> np.ndarray:
    """Apply data-calibrated RealSense D435i optics: auto-exposure, highlight bloom, gyro motion blur, WB, noise, JPEG."""
    img = rgb.astype(np.float32)

    # 1. Auto-exposure gain matching real office luminance distribution (p10=92, p50=113, p90=136)
    cur_luma = max(float(img.mean()), 10.0)
    desired_luma = float(np.clip(rng.normal(target_luma_mean, 14.0), 82.0, 145.0))
    gain = np.clip(desired_luma / cur_luma, 0.72, 1.55)
    img *= gain

    # 2. Mild white-balance drift (real office warm/cool window mix)
    wb = np.array([rng.normal(1.01, 0.03), 1.0, rng.normal(0.97, 0.04)], dtype=np.float32)
    img *= wb[None, None, :]

    # 3. Highlight bloom (bright door/window glare seen in real frames)
    bright = np.clip((img - 215.0) / 40.0, 0.0, 1.0)
    if bright.max() > 0.05:
        bloom = cv2.GaussianBlur(bright, (0, 0), sigmaX=7.0) * 35.0
        img += bloom

    # 4. Gyro-coupled directional motion blur (calibrated from real corr(log(lap), gyro) = -0.604)
    #    At gyro=5 deg/s -> k=1 (sharp); gyro=25 deg/s -> k=7; gyro=60 deg/s -> k=15
    k = int(round(1 + 0.24 * max(0.0, gyro_deg_s - 4.0)))
    k = min(k, 21)
    if k >= 3:
        if k % 2 == 0:
            k += 1
        angle = rng.uniform(-20.0, 20.0)  # horizontal yaw dominant during turns/walk
        kernel = np.zeros((k, k), dtype=np.float32)
        kernel[k // 2, :] = 1.0
        M = cv2.getRotationMatrix2D((k / 2.0, k / 2.0), angle, 1.0)
        kernel = cv2.warpAffine(kernel, M, (k, k))
        kernel /= max(kernel.sum(), 1e-6)
        img = cv2.filter2D(img, -1, kernel)

    # 5. Subtle defocus + RealSense read/shot noise
    img = cv2.GaussianBlur(img, (3, 3), 0.55)
    sigma = np.sqrt(np.clip(img, 0, 255) * 0.08 + 1.5)
    img += rng.normal(0.0, 1.0, img.shape).astype(np.float32) * sigma

    # 6. Realistic JPEG compression (matches real 18-25 KB 640x480 frames)
    u8 = np.clip(img, 0, 255).astype(np.uint8)
    ok, buf = cv2.imencode(".jpg", cv2.cvtColor(u8, cv2.COLOR_RGB2BGR), [int(cv2.IMWRITE_JPEG_QUALITY), int(rng.integers(72, 86))])
    if ok:
        u8 = cv2.cvtColor(cv2.imdecode(buf, cv2.IMREAD_COLOR), cv2.COLOR_BGR2RGB)
    return u8


def camera_descriptor_8x8(rgb: np.ndarray) -> np.ndarray:
    """Exact 8x8 RGB + X/Y gradient descriptor (320 floats) from jo/world-model `camera_scorer.py`."""
    small = cv2.resize(rgb, (8, 8), interpolation=cv2.INTER_AREA).astype(np.float32) / 255.0
    luma = 0.299 * small[:, :, 0] + 0.587 * small[:, :, 1] + 0.114 * small[:, :, 2]
    gx = np.zeros_like(luma)
    gy = np.zeros_like(luma)
    gx[:, 1:-1] = 0.5 * (luma[:, 2:] - luma[:, :-2])
    gy[1:-1, :] = 0.5 * (luma[2:, :] - luma[:-2, :])
    return np.concatenate([small.reshape(-1), gx.reshape(-1), gy.reshape(-1)]).astype(np.float32)


def render_cam_pose(renderer: mujoco.Renderer, model: mujoco.MjModel, data: mujoco.MjData,
                    cam_pos_w: np.ndarray, R_wc: np.ndarray) -> np.ndarray:
    """Render MuJoCo camera where R_wc columns are [+X right, +Y down, +Z forward] -> MuJoCo [+X right, +Y up, -Z forward]."""
    cam_id = model.camera("head_cam").id
    # Convert optical frame (+X right, +Y down, +Z fwd) to OpenGL/MuJoCo camera frame (+X right, +Y up, -Z fwd)
    R_mj = np.column_stack([R_wc[:, 0], -R_wc[:, 1], -R_wc[:, 2]])
    # Set world-space camera pose via data.cam_xpos / data.cam_xmat
    data.cam_xpos[cam_id] = cam_pos_w
    data.cam_xmat[cam_id] = R_mj.reshape(-1)
    # Also update model pos/quat so mj_forward or renderer.update_scene doesn't overwrite
    model.cam_pos[cam_id] = cam_pos_w
    quat = np.empty(4, dtype=np.float64)
    mujoco.mju_mat2Quat(quat, R_mj.reshape(-1))
    model.cam_quat[cam_id] = quat
    mujoco.mj_forward(model, data)
    renderer.update_scene(data, camera="head_cam")
    return renderer.render()


def validate_camera_realism() -> dict:
    """Render matched walk poses in Flat MuJoCo vs Colored+Optics MuJoCo and compare against Real frames."""
    meta = json.load(open(BASE / "20261105-214139/meta.json"))
    fwd = np.asarray(meta["mapper_at_start"]["forward_l"], dtype=np.float64)
    poses3d = np.load(BASE / "build-level2/poses3d.npy").copy()
    lv = np.load(BASE / "build-level2/level3d.npz")
    trail = np.load(BASE / "build-level2/trail.npy")
    poses3d[:, 2, 3] -= float(lv["floor_z"])
    t_frames = trail["t"]
    Rc, tc = cam_in_l(fwd, pitch_deg=26.0, yaw_deg=-4.0, roll_deg=0.0, off_fwd=0.057, off_down=0.0)

    cam_recs = json.load(open(OUT / "camera_frame_records.json"))
    m_flat = mujoco.MjModel.from_xml_path(str(OUT / "office_flat_cam.xml"))
    d_flat = mujoco.MjData(m_flat)
    r_flat = mujoco.Renderer(m_flat, height=480, width=640)

    m_col = mujoco.MjModel.from_xml_path(str(OUT / "office_colored.xml"))
    d_col = mujoco.MjData(m_col)
    r_col = mujoco.Renderer(m_col, height=480, width=640)

    rng = np.random.default_rng(123)
    # Evaluate across 60 evenly spaced frames along the walk
    indices = np.linspace(5, len(cam_recs) - 6, 60, dtype=int)
    mae_flat, mae_col, mae_real_opt = [], [], []
    cos_flat, cos_col, cos_real_opt = [], [], []
    luma_real_all, luma_flat_all, luma_opt_all = [], [], []
    lap_real_all, lap_flat_all, lap_opt_all = [], [], []

    showcase = []
    showcase_picks = {indices[6], indices[18], indices[33], indices[48]}

    for idx in indices:
        rec = cam_recs[idx]
        path = BASE / "20261105-214139/camera" / rec["file"]
        bgr = cv2.imread(str(path))
        if bgr is None:
            continue
        real_rgb = cv2.cvtColor(bgr[:-32, :, :], cv2.COLOR_BGR2RGB)
        t_cam = rec["t_host"] + 0.10
        k = int(np.clip(np.searchsorted(t_frames, t_cam), 1, len(t_frames) - 1))
        k = k if abs(t_frames[k] - t_cam) < abs(t_frames[k - 1] - t_cam) else k - 1
        T = poses3d[k]
        cam_pos_w = T[:3, :3] @ tc + T[:3, 3]
        R_wc = T[:3, :3] @ Rc

        img_flat = render_cam_pose(r_flat, m_flat, d_flat, cam_pos_w, R_wc)[:-32, :, :]
        img_col = render_cam_pose(r_col, m_col, d_col, cam_pos_w, R_wc)[:-32, :, :]
        gyro_val = rec["gyro_deg_s"] if rec["gyro_deg_s"] is not None else 12.0
        img_opt = apply_realistic_realsense_optics(img_col, gyro_val, rng)

        d_r = camera_descriptor_8x8(real_rgb)
        d_f = camera_descriptor_8x8(img_flat)
        d_c = camera_descriptor_8x8(img_col)
        d_o = camera_descriptor_8x8(img_opt)

        mae_flat.append(float(np.mean(np.abs(d_r[:192] - d_f[:192]))))
        mae_col.append(float(np.mean(np.abs(d_r[:192] - d_c[:192]))))
        mae_real_opt.append(float(np.mean(np.abs(d_r[:192] - d_o[:192]))))

        def cos_sim(a, b):
            return float(np.dot(a, b) / (np.linalg.norm(a) * np.linalg.norm(b) + 1e-8))
        cos_flat.append(cos_sim(d_r[:192], d_f[:192]))
        cos_col.append(cos_sim(d_r[:192], d_c[:192]))
        cos_real_opt.append(cos_sim(d_r[:192], d_o[:192]))

        for arr, im in [(luma_real_all, real_rgb), (luma_flat_all, img_flat), (luma_opt_all, img_opt)]:
            g = cv2.cvtColor(im, cv2.COLOR_RGB2GRAY).astype(np.float32)
            arr.append(float(g.mean()))
        for arr, im in [(lap_real_all, real_rgb), (lap_flat_all, img_flat), (lap_opt_all, img_opt)]:
            g = cv2.cvtColor(im, cv2.COLOR_RGB2GRAY).astype(np.float32)
            arr.append(float(cv2.Laplacian(g, cv2.CV_32F).var()))

        if idx in showcase_picks:
            showcase.append((rec["file"], gyro_val, real_rgb, img_flat, img_opt))

    r_flat.close()
    r_col.close()

    # Build side-by-side comparison grid
    fig, axes = plt.subplots(len(showcase), 3, figsize=(13, 3.2 * len(showcase)), dpi=130)
    if len(showcase) == 1:
        axes = axes[None, :]
    titles = ["Real G1 Head Camera", "Stock Flat MuJoCo (untextured)", "Colored Office + Realistic Optics (ours)"]
    for row, (fname, gv, im_r, im_f, im_o) in enumerate(showcase):
        for col, im in enumerate([im_r, im_f, im_o]):
            axes[row, col].imshow(im)
            axes[row, col].axis("off")
            if row == 0:
                axes[row, col].set_title(titles[col], fontsize=11, fontweight="bold")
        axes[row, 0].text(8, 22, f"{fname[:-4]} | gyro={gv:.1f}°/s", color="yellow",
                          fontsize=8, bbox=dict(facecolor="black", alpha=0.55, pad=2))
    plt.tight_layout()
    plt.savefig(OUT / "camera_realism_comparison.png")
    plt.close(fig)

    return {
        "frames_evaluated": len(mae_flat),
        "desc_8x8_rgb_mae": {
            "stock_flat_mujoco": round(float(np.mean(mae_flat)), 4),
            "colored_mujoco_clean": round(float(np.mean(mae_col)), 4),
            "colored_plus_realistic_optics": round(float(np.mean(mae_real_opt)), 4),
            "mae_reduction_pct": round(100.0 * (1.0 - np.mean(mae_real_opt) / max(np.mean(mae_flat), 1e-6)), 1),
        },
        "desc_8x8_rgb_cosine": {
            "stock_flat_mujoco": round(float(np.mean(cos_flat)), 4),
            "colored_mujoco_clean": round(float(np.mean(cos_col)), 4),
            "colored_plus_realistic_optics": round(float(np.mean(cos_real_opt)), 4),
        },
        "luma_mean_median": {
            "real": round(float(np.median(luma_real_all)), 1),
            "stock_flat_mujoco": round(float(np.median(luma_flat_all)), 1),
            "colored_plus_realistic_optics": round(float(np.median(luma_opt_all)), 1),
        },
        "sharpness_lap_var_median": {
            "real": round(float(np.median(lap_real_all)), 1),
            "stock_flat_mujoco": round(float(np.median(lap_flat_all)), 1),
            "colored_plus_realistic_optics": round(float(np.median(lap_opt_all)), 1),
        },
    }


def main():
    lidar_cal = fit_realistic_lidar_model()
    lidar_val = validate_lidar_realism()
    color_info = colorize_office_mujoco()
    cam_val = validate_camera_realism()
    result = {
        "lidar_calibration": lidar_cal,
        "lidar_validation": lidar_val,
        "office_colorization": color_info,
        "camera_validation": cam_val,
    }
    json.dump(result, open(OUT / "realism_validation.json", "w"), indent=2)
    print(json.dumps(result, indent=2))


if __name__ == "__main__":
    main()
