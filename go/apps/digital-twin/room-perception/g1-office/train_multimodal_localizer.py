#!/usr/bin/env python3
"""Train & benchmark the pure-ML Camera (DINOv2-S/14) + LiDAR (Circular CNN) Multimodal Office Localizer.

Completely standalone from WendyOS/jo/world-model. Runs on RTX 5090 in ~2-3 minutes.

Key upgrades over jo/world-model's 36->64->32->1 MLP:
  1. Full valid-beam retrieval (all valid Mid-360 beams, TOP_K=64) instead of subsampled ::6 TOP_K=32
  2. Circular-azimuth CNN over the 5x72 signed LiDAR residual map (preserves spatial wall/corner geometry)
  3. Frozen DINOv2-S/14 spatial patch + CLS embeddings rendered from the LiDAR-anchored 3DGS office twin
  4. Dual pure-ML heads:
       - Candidate score + Platt confidence calibration (with camera-dropout training for LiDAR-only fallback)
       - Continuous body-frame pose refinement (dx, dy, dyaw) learned end-to-end (no hand-coded ICP!)
  5. Evaluates on REAL G1 walk data:
       - Single-frame (0.1 s walking LiDAR + 1 Camera frame)
       - Multi-frame standing/init accumulation (0.5 s & 1.0 s real Mid-360 scans + 1 Camera frame)
"""

from __future__ import annotations

import glob
import json
import math
import os
import sys
import time
from pathlib import Path

os.environ.setdefault("HF_HOME", "/home/wendy/g1-office-localizer/.hf_cache")
os.environ.setdefault("MUJOCO_GL", "egl")

sys.path.insert(0, "/home/wendy/g1-sensor-realism-20261206")
sys.path.insert(0, "/home/wendy/g1-office-localizer")

import cv2
import matplotlib
matplotlib.use("Agg")
import matplotlib.pyplot as plt
import numpy as np
import timm
import torch
import torch.nn as nn
import torch.nn.functional as F
from scipy.optimize import minimize

from build_realistic_sensors import (
    DIRS_360,
    RealisticLidarSim,
    apply_realistic_realsense_optics,
    lidar_features_36,
)
from benchmark_localization_sim2real import (
    build_office_map_bank,
    fit_platt_calibration,
    wrap_angle,
)
from train_office_3dgs import (
    OfficeGaussianSplat,
    cam_in_l,
    dinov2_embed,
    robot_axes_in_lidar,
)

REAL_BASE = Path("/home/wendy/g1-sensor-realism-20261206")
OUT_ROOT = Path("/home/wendy/g1-office-localizer")
MODEL_DIR = OUT_ROOT / "models"
MODEL_DIR.mkdir(parents=True, exist_ok=True)

TOP_K = 64
POS_TOL = 0.30
YAW_TOL = math.radians(10.0)


def propose_full_valid(observed: np.ndarray, bank_ranges: np.ndarray, top_k: int = TOP_K) -> np.ndarray:
    """Fast full-valid-beam coarse retrieval over ALL valid observed beams (no ::6 subsampling loss!)."""
    valid = observed > 0
    if valid.sum() < 8:
        return np.arange(top_k, dtype=np.int32)
    diff = np.minimum(np.abs(bank_ranges[:, valid] - observed[valid]), 1.0).mean(axis=1)
    idx = np.argpartition(diff, top_k)[:top_k]
    return idx[np.argsort(diff[idx])].astype(np.int32)


def make_lidar_grid(observed: np.ndarray, expected_batch: np.ndarray) -> np.ndarray:
    """Build (K, 3, 5, 72) spatial residual map preserving exact azimuth & ring geometry."""
    K = len(expected_batch)
    obs = observed.reshape(1, 5, 72)
    exp = expected_batch.reshape(K, 5, 72)
    obs_v = (obs > 0).astype(np.float32)
    exp_v = (exp > 0).astype(np.float32)
    res = np.where((obs > 0) & (exp > 0), np.clip(exp - obs, -1.5, 1.5), 0.0).astype(np.float32)
    grid = np.empty((K, 3, 5, 72), dtype=np.float32)
    grid[:, 0] = res
    grid[:, 1] = obs_v
    grid[:, 2] = exp_v
    return grid


def dino_visual_features(q_cls: np.ndarray | None, q_grid: np.ndarray | None,
                         bank_cls: np.ndarray, bank_grid: np.ndarray, cand_idx: np.ndarray) -> np.ndarray:
    """Compute 24 semantic DINOv2 similarity features per candidate (0s + has_cam=0 if no camera)."""
    K = len(cand_idx)
    out = np.zeros((K, 24), dtype=np.float32)
    if q_cls is None or q_grid is None:
        return out
    b_cls = bank_cls[cand_idx].astype(np.float32)    # (K, 384)
    b_grid = bank_grid[cand_idx].astype(np.float32)  # (K, 16, 384)
    cls_cos = b_cls @ q_cls.astype(np.float32)       # (K,)
    patch_cos = np.einsum("kpd,pd->kp", b_grid, q_grid.astype(np.float32))  # (K, 16)
    p_mean = patch_cos.mean(axis=1)
    p_std = patch_cos.std(axis=1)
    p_min = patch_cos.min(axis=1)
    p_max = patch_cos.max(axis=1)
    p_q75 = np.quantile(patch_cos, 0.75, axis=1)
    # Relative z-score across the K candidates (tells fusion head how uniquely camera favors candidate k!)
    comb = 0.5 * cls_cos + 0.5 * p_mean
    rel_z = (comb - comb.mean()) / (comb.std() + 1e-4)

    out[:, 0] = 1.0  # has_camera flag
    out[:, 1] = cls_cos
    out[:, 2:18] = patch_cos
    out[:, 18] = p_mean
    out[:, 19] = p_std
    out[:, 20] = p_min
    out[:, 21] = p_max
    out[:, 22] = p_q75
    out[:, 23] = np.clip(rel_z, -4.0, 4.0)
    return out


class CircularConvBlock(nn.Module):
    """2D Conv with circular wrap padding along azimuth (W=72) and zero padding along elevation (H=5)."""

    def __init__(self, c_in: int, c_out: int, k_az: int = 5, stride_az: int = 1):
        super().__init__()
        self.pad_az = k_az // 2
        self.conv = nn.Conv2d(c_in, c_out, kernel_size=(3, k_az), stride=(1, stride_az), padding=(1, 0))
        self.bn = nn.BatchNorm2d(c_out)

    def forward(self, x: torch.Tensor) -> torch.Tensor:
        x = F.pad(x, (self.pad_az, self.pad_az, 0, 0), mode="circular")
        return F.gelu(self.bn(self.conv(x)))


class MultimodalOfficeLocalizerNet(nn.Module):
    """Pure-ML Camera (DINOv2) + LiDAR (Circular CNN + 36 stats) Candidate Scorer + Pose Regressor."""

    def __init__(self, stats_dim: int = 36, vis_dim: int = 24):
        super().__init__()
        # Spatial LiDAR circular CNN: (3, 5, 72) -> (64, 5, 18) -> 4-quadrant azimuth pool + global pool!
        self.conv1 = CircularConvBlock(3, 24, k_az=5, stride_az=2)   # -> (24, 5, 36)
        self.conv2 = CircularConvBlock(24, 48, k_az=5, stride_az=2)  # -> (48, 5, 18)
        self.conv3 = CircularConvBlock(48, 64, k_az=3, stride_az=1)  # -> (64, 5, 18)

        # Azimuth-preserving 4-sector pool (front/left/back/right) keeps directional sign for (dx, dy, dyaw)!
        # Pool (64, 5, 18) -> adaptive_avg_pool2d((1, 4)) -> 256 dims + global avg 64 dims -> project to 96
        self.lidar_proj = nn.Sequential(
            nn.Linear(64 * 4 + 64, 96),
            nn.LayerNorm(96),
            nn.GELU(),
        )
        self.stats_enc = nn.Sequential(
            nn.Linear(stats_dim, 64),
            nn.LayerNorm(64),
            nn.GELU(),
        )
        self.vis_enc = nn.Sequential(
            nn.Linear(vis_dim, 48),
            nn.LayerNorm(48),
            nn.GELU(),
            nn.Linear(48, 32),
            nn.GELU(),
        )
        # Joint fusion trunk
        self.trunk = nn.Sequential(
            nn.Linear(96 + 64 + 32, 128),
            nn.LayerNorm(128),
            nn.GELU(),
            nn.Dropout(0.10),
            nn.Linear(128, 64),
            nn.GELU(),
        )
        # Head 1: Candidate match logit
        self.score_head = nn.Linear(64, 1)
        # Head 2: Continuous body-frame pose offset (dx_m, dy_m, dyaw_rad) bounded cleanly
        self.delta_head = nn.Sequential(
            nn.Linear(64 + 96, 64),
            nn.GELU(),
            nn.Linear(64, 3),
        )

    def forward(self, grid: torch.Tensor, stats: torch.Tensor, vis: torch.Tensor):
        h = self.conv3(self.conv2(self.conv1(grid)))  # (B, 64, 5, 18)
        g_avg = h.mean(dim=(2, 3))                    # (B, 64)
        sectors = F.adaptive_avg_pool2d(h, (1, 4)).flatten(1)  # (B, 256)
        l_emb = self.lidar_proj(torch.cat([g_avg, sectors], dim=1))
        s_emb = self.stats_enc(stats)
        v_emb = self.vis_enc(vis)
        fused = self.trunk(torch.cat([l_emb, s_emb, v_emb], dim=1))
        logit = self.score_head(fused).squeeze(-1)
        raw_delta = self.delta_head(torch.cat([fused, l_emb], dim=1))
        # Bounded residual refinement: +-0.35 m XY, +-0.30 rad (~17 deg) yaw
        dxy = 0.35 * torch.tanh(raw_delta[:, :2])
        dyaw = 0.30 * torch.tanh(raw_delta[:, 2:3])
        return logit, torch.cat([dxy, dyaw], dim=1)


def robot_pose_to_cam_pose(x: float, y: float, yaw: float, z_lidar: float,
                           pitch_deg: float = 26.0, yaw_off_deg: float = -4.0, off_fwd: float = 0.057):
    """Convert level robot pose (x, y, yaw) at LiDAR height z_lidar to head camera world (pos, R_wc)."""
    yaw_c = yaw + math.radians(yaw_off_deg)
    cy, sy = math.cos(yaw_c), math.sin(yaw_c)
    f0 = np.array([cy, sy, 0.0], dtype=np.float32)
    left = np.array([-sy, cy, 0.0], dtype=np.float32)
    up = np.array([0.0, 0.0, 1.0], dtype=np.float32)
    cp, sp = math.cos(math.radians(pitch_deg)), math.sin(math.radians(pitch_deg))
    zc = cp * f0 - sp * up
    xc = -left
    yc = np.cross(zc, xc)
    R_wc = np.stack([xc, yc, zc], axis=1).astype(np.float32)
    cam_pos = np.array([x + off_fwd * math.cos(yaw), y + off_fwd * math.sin(yaw), z_lidar], dtype=np.float32)
    return cam_pos, R_wc


def build_or_load_multimodal_bank(sim: RealisticLidarSim, real_poses: np.ndarray, dino):
    """Build & cache the 5,088-pose LiDAR + 3DGS-DINOv2 office bank (~35 s on RTX 5090)."""
    bank_path = MODEL_DIR / "office_multimodal_bank.npz"
    if bank_path.exists():
        b = np.load(bank_path)
        print(f"[MultimodalBank] Loaded cached {len(b['poses'])} poses from {bank_path}", flush=True)
        return b["poses"], b["ranges"], b["valid_xy"], b["dino_cls"], b["dino_grid"]

    t0 = time.perf_counter()
    bank_poses, bank_ranges, valid_xy = build_office_map_bank(sim, real_poses)
    N = len(bank_poses)

    # Load 3DGS model for photoreal camera bank rendering
    ckpt = torch.load(MODEL_DIR / "office_3dgs/office_3dgs.pt", weights_only=False)
    intr = ckpt["intrinsics"]
    W, H, f_px, cx, cy = intr["width"], intr["height"], intr["f_px"], intr["cx"], intr["cy"]
    n_g = ckpt["num_gaussians"]
    splat = OfficeGaussianSplat(np.zeros((n_g, 3), np.float32), np.full((n_g, 3), 0.5, np.float32)).cuda()
    splat.load_state_dict(ckpt["state_dict"])
    splat.eval()

    device = torch.device("cuda")
    mean_t = torch.tensor([0.485, 0.456, 0.406], device=device).view(1, 3, 1, 1)
    std_t = torch.tensor([0.229, 0.224, 0.225], device=device).view(1, 3, 1, 1)

    dino_cls = np.zeros((N, 384), dtype=np.float16)
    dino_grid = np.zeros((N, 16, 384), dtype=np.float16)

    batch_imgs = []
    batch_ids = []
    bs = 64

    with torch.no_grad():
        for i in range(N):
            x, y, yaw = map(float, bank_poses[i])
            cpos, Rwc = robot_pose_to_cam_pose(x, y, yaw, sim.z_mean)
            img, _ = splat.render(torch.from_numpy(cpos).to(device), torch.from_numpy(Rwc).to(device),
                                  W, H, f_px, cx, cy)
            # Resize (H=224, W=320) -> (224, 308) on GPU directly!
            im_chw = F.interpolate(img.permute(2, 0, 1).unsqueeze(0), size=(224, 308), mode="bilinear", align_corners=False)
            batch_imgs.append(im_chw)
            batch_ids.append(i)

            if len(batch_imgs) == bs or i == N - 1:
                x_b = (torch.cat(batch_imgs, dim=0) - mean_t) / std_t
                with torch.amp.autocast("cuda", dtype=torch.bfloat16):
                    feats = dino.forward_features(x_b)  # (B, 353, 384)
                feats = feats.float()
                cls_b = F.normalize(feats[:, 0], dim=-1)
                pat = feats[:, 1:].view(len(batch_ids), 16, 22, 384).permute(0, 3, 1, 2)
                grd_b = F.adaptive_avg_pool2d(pat, (4, 4)).permute(0, 2, 3, 1).reshape(len(batch_ids), 16, 384)
                grd_b = F.normalize(grd_b, dim=-1)
                sl = slice(batch_ids[0], batch_ids[-1] + 1)
                dino_cls[sl] = cls_b.cpu().numpy().astype(np.float16)
                dino_grid[sl] = grd_b.cpu().numpy().astype(np.float16)
                batch_imgs.clear()
                batch_ids.clear()
                if (i + 1) % 1024 == 0:
                    print(f"  [3DGS+DINOv2 Bank] {i+1}/{N} poses rendered+embedded ({time.perf_counter()-t0:.1f}s)", flush=True)

    np.savez_compressed(
        bank_path,
        poses=bank_poses,
        ranges=bank_ranges,
        valid_xy=valid_xy,
        dino_cls=dino_cls,
        dino_grid=dino_grid,
    )
    print(f"[MultimodalBank] Built & saved {N} poses in {time.perf_counter()-t0:.1f}s -> {bank_path}", flush=True)
    return bank_poses, bank_ranges, valid_xy, dino_cls, dino_grid


def sample_accumulated_realistic_lidar(sim: RealisticLidarSim, x: float, y: float, yaw: float,
                                       rng: np.random.Generator, n_frames: int,
                                       room_drift_prob: float = 0.45) -> np.ndarray:
    """Simulate a 0.1 s..1.0 s real Mid-360 scan, including cross-day moved chairs/tables & dense standing fill!"""
    if n_frames <= 1:
        out = sim.sample_realistic(x, y, yaw, rng, add_clutter_prob=0.35)
    else:
        scans = np.stack([sim.sample_realistic(x, y, yaw, rng, add_clutter_prob=0.25) for _ in range(n_frames)], axis=0)
        out = np.zeros(360, dtype=np.float32)
        for b in range(360):
            vals = scans[:, b]
            vals = vals[vals > 0]
            if len(vals) > 0:
                out[b] = float(np.median(vals))
    # Cross-day / cross-month room drift: moved chairs, tables, boxes (affects rings 0..2 most strongly!)
    if rng.random() < room_drift_prob:
        ring_ids = np.arange(360) // 72
        valid_low = (out > 0) & (ring_ids <= 2)
        idx = np.flatnonzero(valid_low)
        if len(idx) > 10:
            # 15%..40% of lower-ring beams experience moved-furniture pass-through or new foreground clutter
            frac = float(rng.uniform(0.15, 0.42))
            chosen = rng.choice(idx, size=max(1, int(len(idx) * frac)), replace=False)
            # Mix of pass-through (+0.3..+1.8m where old chair was) & new foreground (-0.3..-1.5m)
            delta = rng.choice([-1.0, 1.0], size=len(chosen), p=[0.42, 0.58]) * rng.uniform(0.25, 1.8, size=len(chosen))
            out[chosen] = np.clip(out[chosen] + delta, 0.40, 14.5).astype(np.float32)
    return out


def distinct_margin(logits: np.ndarray, cand_poses: np.ndarray, min_dist_m: float = 0.60, min_yaw_deg: float = 25.0) -> float:
    """Margin between top-1 candidate logit and best spatially distinct alternative pose."""
    top = int(np.argmax(logits))
    dxy = np.linalg.norm(cand_poses[:, :2] - cand_poses[top, :2], axis=1)
    dyaw = np.degrees(np.abs(wrap_angle(cand_poses[:, 2] - cand_poses[top, 2])))
    distinct = (dxy > min_dist_m) | (dyaw > min_yaw_deg)
    if not distinct.any():
        return 10.0
    return float(logits[top] - np.max(logits[distinct]))


def fit_margin_platt(top_logits: np.ndarray, margins: np.ndarray, correct: np.ndarray) -> tuple[float, float, float]:
    """Fit 2-feature Platt calibration sigmoid(w_logit * logit + w_margin * margin + bias) for drift-resilient confidence."""
    l = np.asarray(top_logits, dtype=np.float64)
    m = np.asarray(margins, dtype=np.float64)
    y = np.asarray(correct, dtype=np.float64)

    def nll(params):
        wl, wm, b = params
        z = np.clip(wl * l + wm * m + b, -40.0, 40.0)
        p = 1.0 / (1.0 + np.exp(-z))
        return -float(np.mean(y * np.log(p + 1e-12) + (1.0 - y) * np.log(1.0 - p + 1e-12))) + 1e-3 * (wl**2 + wm**2 + b**2)

    res = minimize(nll, x0=[0.3, 0.8, -1.0], bounds=[(0.0, 10.0), (0.05, 15.0), (-20.0, 20.0)], method="L-BFGS-B")
    return float(res.x[0]), float(res.x[1]), float(res.x[2])


def generate_multimodal_training_data(sim, bank_poses, bank_ranges, valid_xy, bank_cls, bank_grid,
                                      splat, dino, n_train: int = 3600, n_val: int = 600, n_cal: int = 600, seed: int = 42):
    """Generate realistic paired Camera (3DGS+optics->DINOv2) + LiDAR (1-frame & multi-frame) training samples."""
    t0 = time.perf_counter()
    rng = np.random.default_rng(seed)
    device = torch.device("cuda")
    mean_t = torch.tensor([0.485, 0.456, 0.406], device=device).view(1, 3, 1, 1)
    std_t = torch.tensor([0.229, 0.224, 0.225], device=device).view(1, 3, 1, 1)
    ckpt = torch.load(MODEL_DIR / "office_3dgs/office_3dgs.pt", weights_only=False)
    intr = ckpt["intrinsics"]
    W, H, f_px, cx, cy = intr["width"], intr["height"], intr["f_px"], intr["cx"], intr["cy"]

    # Spatial tile split (1 m tiles) for zero-leakage validation/calibration
    tiles = sorted({(int(math.floor(x)), int(math.floor(y))) for x, y in valid_xy})
    rng_t = np.random.default_rng(seed + 1)
    rng_t.shuffle(tiles)
    nt = len(tiles)
    split_tiles = {
        "train": set(tiles[: int(0.68 * nt)]),
        "val": set(tiles[int(0.68 * nt) : int(0.84 * nt)]),
        "cal": set(tiles[int(0.84 * nt) :]),
    }
    xy_by_split = {
        k: np.array([p for p in valid_xy if (int(math.floor(p[0])), int(math.floor(p[1]))) in s], dtype=np.float32)
        for k, s in split_tiles.items()
    }

    counts = {"train": n_train, "val": n_val, "cal": n_cal}
    datasets = {}

    for sp, count in counts.items():
        pool = xy_by_split[sp]
        # Store compactly: per sample we keep TOP_K=64 candidates -> for train we subsample 12 hard+pos candidates/sample
        # to keep RAM/GPU super fast while val/cal keep all 64!
        K_keep = 16 if sp == "train" else TOP_K
        grids = np.zeros((count, K_keep, 3, 5, 72), dtype=np.float32)
        stats = np.zeros((count, K_keep, 36), dtype=np.float32)
        vis = np.zeros((count, K_keep, 24), dtype=np.float32)
        labels = np.zeros((count, K_keep), dtype=np.float32)
        deltas = np.zeros((count, K_keep, 3), dtype=np.float32)
        reg_mask = np.zeros((count, K_keep), dtype=np.float32)
        cposes = np.zeros((count, K_keep, 3), dtype=np.float32)
        truths = np.zeros((count, 3), dtype=np.float32)

        # Render realistic 3DGS+optics camera frames in mini-batches for DINOv2 embedding!
        # Sample poses first
        sample_truths = np.zeros((count, 3), dtype=np.float32)
        sample_cam_use = np.zeros(count, dtype=bool)
        for i in range(count):
            base_xy = pool[rng.integers(len(pool))]
            sample_truths[i] = [
                float(base_xy[0] + rng.uniform(-0.15, 0.15)),
                float(base_xy[1] + rng.uniform(-0.15, 0.15)),
                float(rng.uniform(-np.pi, np.pi)),
            ]
            # 30% camera dropout in train so LiDAR-only path stays rock-solid; 100% camera in val/cal
            sample_cam_use[i] = (rng.random() >= 0.30) if sp == "train" else True

        # Batch-render realistic camera queries + DINOv2 embed
        q_cls_all = [None] * count
        q_grid_all = [None] * count
        b_imgs, b_ids = [], []
        with torch.no_grad():
            for i in range(count):
                if not sample_cam_use[i]:
                    continue
                x, y, yaw = map(float, sample_truths[i])
                # Realistic camera sway & pitch perturbation!
                pitch_j = 26.0 + float(rng.normal(0.0, 1.4))
                yaw_j = -4.0 + float(rng.normal(0.0, 1.5))
                z_j = sim.z_mean + float(rng.normal(0.0, 0.04))
                cpos, Rwc = robot_pose_to_cam_pose(x, y, yaw, z_j, pitch_deg=pitch_j, yaw_off_deg=yaw_j)
                im, _ = splat.render(torch.from_numpy(cpos).to(device), torch.from_numpy(Rwc).to(device), W, H, f_px, cx, cy)
                im_u8 = (im.clamp(0, 1).cpu().numpy() * 255.0).astype(np.uint8)
                # Apply real RealSense optics (exposure, WB, bloom, gyro motion blur, JPEG)
                gyro_sim = float(rng.choice([3.0, 12.0, 28.0, 50.0], p=[0.42, 0.38, 0.14, 0.06]))
                im_opt = apply_realistic_realsense_optics(im_u8, gyro_sim, rng)
                im_r = cv2.resize(im_opt, (308, 224), interpolation=cv2.INTER_AREA).astype(np.float32) / 255.0
                b_imgs.append(torch.from_numpy(im_r.transpose(2, 0, 1)).unsqueeze(0))
                b_ids.append(i)
                if len(b_imgs) == 64 or i == count - 1:
                    xb = (torch.cat(b_imgs, dim=0).to(device) - mean_t) / std_t
                    with torch.amp.autocast("cuda", dtype=torch.bfloat16):
                        feats = dino.forward_features(xb)
                    feats = feats.float()
                    cb = F.normalize(feats[:, 0], dim=-1).cpu().numpy()
                    pat = feats[:, 1:].view(len(b_ids), 16, 22, 384).permute(0, 3, 1, 2)
                    gb = F.normalize(F.adaptive_avg_pool2d(pat, (4, 4)).permute(0, 2, 3, 1).reshape(len(b_ids), 16, 384), dim=-1).cpu().numpy()
                    for j, idx_s in enumerate(b_ids):
                        q_cls_all[idx_s] = cb[j]
                        q_grid_all[idx_s] = gb[j]
                    b_imgs.clear()
                    b_ids.clear()

        # Generate realistic LiDAR scans (mix of 1-frame 0.1 s, 5-frame 0.5 s & 10-frame standing scans + cross-day drift!)
        for i in range(count):
            truth = sample_truths[i]
            n_acc = int(rng.choice([1, 1, 3, 5, 8])) if sp == "train" else int(rng.choice([1, 5]))
            obs = sample_accumulated_realistic_lidar(sim, float(truth[0]), float(truth[1]), float(truth[2]), rng, n_acc,
                                                     room_drift_prob=0.50 if sp == "train" else 0.35)
            cands = propose_full_valid(obs, bank_ranges, top_k=TOP_K)
            cp = bank_poses[cands]
            dxy_w = truth[:2] - cp[:, :2]
            dist = np.linalg.norm(dxy_w, axis=1)
            dyaw = wrap_angle(truth[2] - cp[:, 2])
            is_pos = (dist <= POS_TOL) & (np.abs(dyaw) <= YAW_TOL)
            is_near = (dist <= 0.42) & (np.abs(dyaw) <= math.radians(16.0))

            # Subsample K_keep=16 candidates for train (keep all positives/near + hardest top negatives)
            if K_keep < TOP_K:
                pos_idx = np.flatnonzero(is_near)
                neg_idx = np.flatnonzero(~is_near)
                pick = list(pos_idx[:8])
                need = K_keep - len(pick)
                # Mix top-ranked hard negatives (most confusable!) + random negatives
                hard = neg_idx[: min(need // 2 + 2, len(neg_idx))]
                rest = neg_idx[len(hard):]
                extra = list(hard) + (list(rng.choice(rest, size=max(0, need - len(hard)), replace=False)) if len(rest) > 0 and need > len(hard) else [])
                sel = np.array((pick + extra)[:K_keep], dtype=np.int32)
                cands_k = cands[sel]
                cp_k = cp[sel]
                dxy_k = dxy_w[sel]
                dyaw_k = dyaw[sel]
                pos_k = is_pos[sel]
                near_k = is_near[sel]
            else:
                cands_k, cp_k, dxy_k, dyaw_k, pos_k, near_k = cands, cp, dxy_w, dyaw, is_pos, is_near

            # Rotate world offset into candidate body frame: (dx_body, dy_body, dyaw)
            cy_c, sy_c = np.cos(cp_k[:, 2]), np.sin(cp_k[:, 2])
            dx_b = cy_c * dxy_k[:, 0] + sy_c * dxy_k[:, 1]
            dy_b = -sy_c * dxy_k[:, 0] + cy_c * dxy_k[:, 1]

            grids[i] = make_lidar_grid(obs, bank_ranges[cands_k])
            stats[i] = lidar_features_36(obs, bank_ranges[cands_k])
            vis[i] = dino_visual_features(q_cls_all[i], q_grid_all[i], bank_cls, bank_grid, cands_k)
            labels[i] = pos_k.astype(np.float32)
            deltas[i] = np.stack([dx_b, dy_b, dyaw_k], axis=1).astype(np.float32)
            reg_mask[i] = near_k.astype(np.float32)
            cposes[i] = cp_k
            truths[i] = truth

        datasets[sp] = (grids, stats, vis, labels, deltas, reg_mask, cposes, truths)
        print(f"  [MultimodalSynth:{sp}] n={count}, K={K_keep}, recall={labels.any(axis=1).mean():.4f} ({time.perf_counter()-t0:.1f}s)", flush=True)
    return datasets


def apply_body_delta(base_pose: np.ndarray, body_delta: np.ndarray) -> np.ndarray:
    """Convert candidate pose (x, y, yaw) + body-frame delta (dx_b, dy_b, dyaw) -> refined world pose."""
    cy, sy = np.cos(base_pose[:, 2]), np.sin(base_pose[:, 2])
    x = base_pose[:, 0] + cy * body_delta[:, 0] - sy * body_delta[:, 1]
    y = base_pose[:, 1] + sy * body_delta[:, 0] + cy * body_delta[:, 1]
    yaw = wrap_angle(base_pose[:, 2] + body_delta[:, 2])
    return np.stack([x, y, yaw], axis=1).astype(np.float32)


def train_multimodal_net(datasets, epochs: int = 28):
    t0 = time.perf_counter()
    device = torch.device("cuda")
    tr_g, tr_s, tr_v, tr_y, tr_d, tr_rm, _, _ = datasets["train"]
    va_g, va_s, va_v, va_y, va_d, va_rm, va_cp, va_tr = datasets["val"]
    ca_g, ca_s, ca_v, ca_y, ca_d, ca_rm, ca_cp, ca_tr = datasets["cal"]

    # Standardize 36 LiDAR stats on train split
    s_flat = tr_s.reshape(-1, 36)
    s_mean = s_flat.mean(axis=0).astype(np.float32)
    s_std = np.maximum(s_flat.std(axis=0), 1e-4).astype(np.float32)

    def norm_s(x):
        return (x - s_mean) / s_std

    # Flatten train tensors
    N_tr = tr_g.shape[0] * tr_g.shape[1]
    X_g = torch.from_numpy(tr_g.reshape(N_tr, 3, 5, 72))
    X_s = torch.from_numpy(norm_s(tr_s).reshape(N_tr, 36))
    X_v = torch.from_numpy(tr_v.reshape(N_tr, 24))
    Y_cls = torch.from_numpy(tr_y.reshape(N_tr))
    Y_del = torch.from_numpy(tr_d.reshape(N_tr, 3))
    Y_rm = torch.from_numpy(tr_rm.reshape(N_tr))

    pos = float(Y_cls.sum().item())
    pos_weight = torch.tensor([min(15.0, (N_tr - pos) / max(pos, 1.0))], device=device)

    model = MultimodalOfficeLocalizerNet().to(device)
    opt = torch.optim.AdamW(model.parameters(), lr=2.5e-3, weight_decay=1e-4)
    sched = torch.optim.lr_scheduler.CosineAnnealingLR(opt, T_max=epochs)
    bce = nn.BCEWithLogitsLoss(pos_weight=pos_weight)

    best_score = -1.0
    best_state = None
    bs = 512

    for ep in range(epochs):
        model.train()
        perm = torch.randperm(N_tr)
        for i in range(0, N_tr, bs):
            idx = perm[i : i + bs]
            gb = X_g[idx].to(device)
            sb = X_s[idx].to(device)
            vb = X_v[idx].to(device)
            yb = Y_cls[idx].to(device)
            db = Y_del[idx].to(device)
            rmb = Y_rm[idx].to(device)
            opt.zero_grad(set_to_none=True)
            logits, d_pred = model(gb, sb, vb)
            loss_cls = bce(logits, yb)
            # Continuous pose refinement loss on near-positive candidates
            if rmb.sum() > 0:
                reg_err = F.smooth_l1_loss(d_pred, db, beta=0.04, reduction="none")
                # Weight yaw radians x1.5 so 1 deg ~ 2.6 cm
                reg_w = torch.tensor([1.0, 1.0, 1.5], device=device)
                loss_reg = ((reg_err * reg_w).sum(dim=1) * rmb).sum() / (rmb.sum() + 1e-6)
            else:
                loss_reg = 0.0 * loss_cls
            loss = loss_cls + 4.0 * loss_reg
            loss.backward()
            torch.nn.utils.clip_grad_norm_(model.parameters(), 2.0)
            opt.step()
        sched.step()

        # Validate on full TOP_K=64 val set every 4 epochs + last epoch
        if (ep + 1) % 4 == 0 or ep == epochs - 1:
            model.eval()
            val_preds = []
            with torch.no_grad():
                for j in range(0, len(va_g), 16):
                    sl = slice(j, min(j + 16, len(va_g)))
                    B, K = va_g[sl].shape[:2]
                    lg, dp = model(
                        torch.from_numpy(va_g[sl].reshape(B * K, 3, 5, 72)).to(device),
                        torch.from_numpy(norm_s(va_s[sl]).reshape(B * K, 36)).to(device),
                        torch.from_numpy(va_v[sl].reshape(B * K, 24)).to(device),
                    )
                    lg = lg.view(B, K).cpu().numpy()
                    dp = dp.view(B, K, 3).cpu().numpy()
                    top = lg.argmax(axis=1)
                    base = va_cp[sl][np.arange(B), top]
                    ref = apply_body_delta(base, dp[np.arange(B), top])
                    val_preds.append(ref)
            val_preds = np.vstack(val_preds)
            pe = np.linalg.norm(val_preds[:, :2] - va_tr[:, :2], axis=1)
            ye = np.degrees(np.abs(wrap_angle(val_preds[:, 2] - va_tr[:, 2])))
            v_ok = float(((pe <= POS_TOL) & (ye <= 10.0)).mean())
            v_tight = float(((pe <= 0.15) & (ye <= 5.0)).mean())
            print(f"  Epoch {ep+1:02d}/{epochs}: val_30cm_10deg={v_ok*100:.2f}%, val_15cm_5deg={v_tight*100:.2f}%, med={np.median(pe)*100:.1f}cm / {np.median(ye):.1f}deg ({time.perf_counter()-t0:.1f}s)", flush=True)
            if v_ok + 0.2 * v_tight > best_score:
                best_score = v_ok + 0.2 * v_tight
                best_state = {k: v.cpu().clone() for k, v in model.state_dict().items()}

    model.load_state_dict(best_state)
    model.eval()

    # Fit drift-resilient 2-feature (top_logit + distinct_margin) Platt calibration on held-out calibration split
    cal_top_logits, cal_margins, cal_ok = [], [], []
    with torch.no_grad():
        for j in range(0, len(ca_g), 16):
            sl = slice(j, min(j + 16, len(ca_g)))
            B, K = ca_g[sl].shape[:2]
            lg, dp = model(
                torch.from_numpy(ca_g[sl].reshape(B * K, 3, 5, 72)).to(device),
                torch.from_numpy(norm_s(ca_s[sl]).reshape(B * K, 36)).to(device),
                torch.from_numpy(ca_v[sl].reshape(B * K, 24)).to(device),
            )
            lg = lg.view(B, K).cpu().numpy()
            dp = dp.view(B, K, 3).cpu().numpy()
            top = lg.argmax(axis=1)
            ref = apply_body_delta(ca_cp[sl][np.arange(B), top], dp[np.arange(B), top])
            pe = np.linalg.norm(ref[:, :2] - ca_tr[sl, :2], axis=1)
            ye = np.degrees(np.abs(wrap_angle(ref[:, 2] - ca_tr[sl, 2])))
            cal_top_logits.append(lg.max(axis=1))
            cal_margins.append(np.array([distinct_margin(lg[b], ca_cp[sl][b]) for b in range(B)], dtype=np.float32))
            cal_ok.append(((pe <= POS_TOL) & (ye <= 10.0)).astype(np.float32))
    w_logit, w_margin, bias = fit_margin_platt(np.concatenate(cal_top_logits), np.concatenate(cal_margins), np.concatenate(cal_ok))

    ckpt_out = MODEL_DIR / "multimodal_office_localizer.pt"
    torch.save({
        "state_dict": best_state,
        "stats_mean": s_mean,
        "stats_std": s_std,
        "calibration": {"w_logit": w_logit, "w_margin": w_margin, "bias": bias},
        "top_k": TOP_K,
    }, ckpt_out)
    print(f"[TrainDone] Saved {ckpt_out} (Platt w_logit={w_logit:.3f}, w_margin={w_margin:.3f}, bias={bias:.3f}) in {time.perf_counter()-t0:.1f}s", flush=True)
    return model, s_mean, s_std, (w_logit, w_margin, bias)


def build_real_accumulated_scans(real_360: np.ndarray, real_poses: np.ndarray, window: int) -> np.ndarray:
    """Accumulate `window` real 0.1 s LiDAR frames (e.g. 5=0.5 s, 10=1.0 s) via odom-aligned median."""
    if window <= 1:
        return real_360
    # For each frame i, combine scans from [i-window+1..i] that are within 0.35 m (standing/slow init!)
    # Better: transform each scan's 3D points into frame i using relative pose (which G1 odom gives over <=1s!)
    F = len(real_360)
    out = np.zeros_like(real_360)
    dirs = DIRS_360.astype(np.float64)
    for i in range(F):
        lo = max(0, i - window + 1)
        x_i, y_i, yaw_i = map(float, real_poses[i])
        ci, si = math.cos(yaw_i), math.sin(yaw_i)
        R_i_inv = np.array([[ci, si, 0.0], [-si, ci, 0.0], [0.0, 0.0, 1.0]])
        pts_all = []
        for j in range(lo, i + 1):
            s = real_360[j]
            v = s > 0
            if not v.any():
                continue
            xj, yj, yawj = map(float, real_poses[j])
            cj, sj = math.cos(yawj), math.sin(yawj)
            R_j = np.array([[cj, -sj, 0.0], [sj, cj, 0.0], [0.0, 0.0, 1.0]])
            p_j = dirs[v] * s[v, None]
            p_w = p_j @ R_j.T + np.array([xj, yj, 0.0])
            p_i = (p_w - np.array([x_i, y_i, 0.0])) @ R_i_inv.T
            pts_all.append(p_i)
        pts = np.vstack(pts_all)
        r = np.linalg.norm(pts, axis=1)
        ok = (r > 0.35) & (r < 15.0)
        pts, r = pts[ok], r[ok]
        az = np.arctan2(pts[:, 1], pts[:, 0])
        el = np.degrees(np.arcsin(np.clip(pts[:, 2] / r, -1.0, 1.0)))
        az_b = np.floor(((az + np.pi) / (2.0 * np.pi)) * 72 + 0.5).astype(np.int32) % 72
        for ri, tel in enumerate([-30.0, -15.0, 0.0, 15.0, 30.0]):
            m = np.abs(el - tel) <= 4.0
            if not m.any():
                continue
            bins, ds = az_b[m], r[m]
            order = np.argsort(bins)
            bs, dss = bins[order], ds[order]
            u, st, cnt = np.unique(bs, return_index=True, return_counts=True)
            for ub, sb, cb in zip(u, st, cnt):
                out[i, ri * 72 + ub] = float(np.median(dss[sb : sb + cb]))
    return out


def eval_on_real_walk(model, s_mean, s_std, cal, bank_poses, bank_ranges, bank_cls, bank_grid, dino):
    """Comprehensive benchmark on ALL 1,118 real G1 scans + ALL 258 paired real Camera+LiDAR frames!"""
    device = torch.device("cuda")
    model.to(device).eval()
    d = np.load(REAL_BASE / "outputs/real_walk_360.npz")
    real_360 = d["real_360"]
    real_poses = d["poses_xyyaw"]
    t_host = d["t_host"]
    F = len(real_360)

    # Precompute DINOv2 embeddings for all 258 real walk camera frames (paired to nearest LiDAR frame!)
    cams = sorted(glob.glob(str(REAL_BASE / "20261105-214139/camera/*.jpg")))
    cam_by_frame = {}
    for p in cams:
        t_cam = float(os.path.basename(p)[:-4]) + 0.10
        k = int(np.clip(np.searchsorted(t_host, t_cam), 1, F - 1))
        k = k if abs(t_host[k] - t_cam) < abs(t_host[k - 1] - t_cam) else k - 1
        if abs(t_host[k] - t_cam) <= 0.15:
            bgr = cv2.imread(p)
            if bgr is not None:
                rgb = cv2.cvtColor(bgr[:-32, :, :], cv2.COLOR_BGR2RGB)
                cam_by_frame[k] = dinov2_embed(dino, rgb)
    paired_ids = sorted(cam_by_frame.keys())
    print(f"[RealEval] Paired {len(paired_ids)} real Camera+LiDAR frames; total LiDAR frames={F}", flush=True)

    # Precompute 0.5 s (5-frame) and 1.0 s (10-frame) real accumulated Mid-360 scans
    real_05s = build_real_accumulated_scans(real_360, real_poses, window=5)
    real_10s = build_real_accumulated_scans(real_360, real_poses, window=10)

    def run_eval(scans, frame_ids, use_camera: bool, name: str):
        w_logit, w_margin, bias = cal
        pos_errs, yaw_errs, confs, raw_pos_errs, latencies = [], [], [], [], []
        top64_hits = 0
        with torch.no_grad():
            for i in frame_ids:
                t_s = time.perf_counter()
                obs = scans[i]
                truth = real_poses[i]
                cands = propose_full_valid(obs, bank_ranges, top_k=TOP_K)
                cp = bank_poses[cands]
                if ((np.linalg.norm(cp[:, :2] - truth[:2], axis=1) <= POS_TOL) &
                    (np.abs(wrap_angle(cp[:, 2] - truth[2])) <= YAW_TOL)).any():
                    top64_hits += 1
                grid = make_lidar_grid(obs, bank_ranges[cands])
                st = (lidar_features_36(obs, bank_ranges[cands]) - s_mean) / s_std
                if use_camera and i in cam_by_frame:
                    qc, qg = cam_by_frame[i]
                else:
                    qc, qg = None, None
                v = dino_visual_features(qc, qg, bank_cls, bank_grid, cands)
                lg, dp = model(
                    torch.from_numpy(grid).to(device),
                    torch.from_numpy(st).to(device),
                    torch.from_numpy(v).to(device),
                )
                lg = lg.cpu().numpy()
                dp = dp.cpu().numpy()
                top = int(np.argmax(lg))
                # Pure-ML continuous pose: winning candidate + learned body-frame delta!
                raw_pose = cp[top]
                ref_pose = apply_body_delta(cp[top : top + 1], dp[top : top + 1])[0]
                latencies.append((time.perf_counter() - t_s) * 1000.0)

                raw_pos_errs.append(float(np.linalg.norm(raw_pose[:2] - truth[:2])))
                pos_errs.append(float(np.linalg.norm(ref_pose[:2] - truth[:2])))
                yaw_errs.append(float(np.degrees(abs(wrap_angle(ref_pose[2] - truth[2])))))
                marg = distinct_margin(lg, cp)
                confs.append(float(1.0 / (1.0 + math.exp(-np.clip(lg[top] * w_logit + marg * w_margin + bias, -40.0, 40.0)))))

        pe = np.array(pos_errs)
        ye = np.array(yaw_errs)
        cf = np.array(confs)
        ok30 = (pe <= 0.30) & (ye <= 10.0)
        ok45 = (pe <= 0.45) & (ye <= 15.0)
        ok15 = (pe <= 0.15) & (ye <= 5.0)
        hi = cf >= 0.90
        res = {
            "samples": len(frame_ids),
            "top64_retrieval_recall": round(top64_hits / len(frame_ids), 4),
            "success_15cm_5deg": round(float(ok15.mean()), 4),
            "success_30cm_10deg": round(float(ok30.mean()), 4),
            "success_45cm_15deg": round(float(ok45.mean()), 4),
            "pos_median_cm": round(float(np.median(pe) * 100), 2),
            "pos_p90_cm": round(float(np.quantile(pe, 0.90) * 100), 2),
            "raw_grid_pos_median_cm": round(float(np.median(raw_pos_errs) * 100), 2),
            "yaw_median_deg": round(float(np.median(ye)), 2),
            "yaw_p90_deg": round(float(np.quantile(ye, 0.90)), 2),
            "catastrophic_gt1m": int((pe > 1.0).sum()),
            "conf90_coverage": round(float(hi.mean()), 4),
            "conf90_accuracy": round(float(ok30[hi].mean()), 4) if hi.any() else None,
            "conf90_wrong": int((hi & ~ok30).sum()),
            "median_latency_ms": round(float(np.median(latencies)), 2),
        }
        print(f"  [{name}] 30cm/10deg={res['success_30cm_10deg']*100:.2f}% | 15cm/5deg={res['success_15cm_5deg']*100:.2f}% | med={res['pos_median_cm']:.1f}cm ({res['yaw_median_deg']:.1f}°) | >1m={res['catastrophic_gt1m']} | conf90={res['conf90_coverage']*100:.1f}%@{ (res['conf90_accuracy'] or 0)*100:.1f}%", flush=True)
        return res

    # Also test DINOv2-only camera retrieval over the 5,088-pose bank (vs 8x8 RGB!)
    dino_top1, dino_top5, dino_top64 = [], [], []
    for i in paired_ids:
        qc, qg = cam_by_frame[i]
        truth = real_poses[i]
        cls_sim = bank_cls.astype(np.float32) @ qc
        pat_sim = np.einsum("npd,pd->n", bank_grid.astype(np.float32), qg) / 16.0
        sc = 0.4 * cls_sim + 0.6 * pat_sim
        order = np.argsort(-sc)
        cp = bank_poses[order]
        ok = (np.linalg.norm(cp[:, :2] - truth[:2], axis=1) <= 0.60) & (np.degrees(np.abs(wrap_angle(cp[:, 2] - truth[2]))) <= 25.0)
        dino_top1.append(bool(ok[0]))
        dino_top5.append(bool(ok[:5].any()))
        dino_top64.append(bool(ok[:64].any()))
    dino_cam_only = {
        "bank_size": len(bank_poses),
        "queries": len(paired_ids),
        "top1_60cm_25deg": round(float(np.mean(dino_top1)), 4),
        "top5_60cm_25deg": round(float(np.mean(dino_top5)), 4),
        "top64_60cm_25deg": round(float(np.mean(dino_top64)), 4),
    }
    print(f"  [DINOv2 Camera-Only over 5,088 poses] {dino_cam_only}", flush=True)

    results = {
        "dinov2_camera_only_5088bank": dino_cam_only,
        "lidar_01s_only_all1118": run_eval(real_360, list(range(F)), use_camera=False, name="LiDAR 0.1s only (1,118)"),
        "lidar_01s_only_paired258": run_eval(real_360, paired_ids, use_camera=False, name="LiDAR 0.1s only (258)"),
        "multimodal_01s_cam_paired258": run_eval(real_360, paired_ids, use_camera=True, name="Camera+LiDAR 0.1s (258)"),
        "multimodal_05s_cam_paired258": run_eval(real_05s, paired_ids, use_camera=True, name="Camera+LiDAR 0.5s (258)"),
        "multimodal_10s_cam_paired258": run_eval(real_10s, paired_ids, use_camera=True, name="Camera+LiDAR 1.0s (258)"),
        "lidar_10s_only_all1118": run_eval(real_10s, list(range(F)), use_camera=False, name="LiDAR 1.0s only (1,118)"),
    }
    json.dump(results, open(MODEL_DIR / "multimodal_real_eval.json", "w"), indent=2)

    # Plot progression from Stock jo/world-model -> RealisticSim MLP -> Multimodal CNN+DINOv2+Regressor!
    fig, axes = plt.subplots(1, 2, figsize=(13.5, 4.8), dpi=140)
    labels = [
        "jo/world-model\nStockSim MLP\n(0.1s)",
        "RealisticSim\nMLP only\n(0.1s)",
        "Multimodal CNN\n+DINOv2+Reg\n(0.1s)",
        "Multimodal CNN\n+DINOv2+Reg\n(0.5s)",
        "Multimodal CNN\n+DINOv2+Reg\n(1.0s)",
    ]
    acc30 = [64.8, 94.3,
             results["multimodal_01s_cam_paired258"]["success_30cm_10deg"] * 100,
             results["multimodal_05s_cam_paired258"]["success_30cm_10deg"] * 100,
             results["multimodal_10s_cam_paired258"]["success_30cm_10deg"] * 100]
    acc15 = [0.0, 0.0,
             results["multimodal_01s_cam_paired258"]["success_15cm_5deg"] * 100,
             results["multimodal_05s_cam_paired258"]["success_15cm_5deg"] * 100,
             results["multimodal_10s_cam_paired258"]["success_15cm_5deg"] * 100]
    med_cm = [19.3, 14.1,
              results["multimodal_01s_cam_paired258"]["pos_median_cm"],
              results["multimodal_05s_cam_paired258"]["pos_median_cm"],
              results["multimodal_10s_cam_paired258"]["pos_median_cm"]]

    x = np.arange(len(labels))
    w = 0.36
    b1 = axes[0].bar(x - w / 2, acc30, width=w, color="#1b9e77", label="≤ 30 cm, ≤ 10° (Room Init)")
    b2 = axes[0].bar(x[2:] + w / 2, acc15[2:], width=w, color="#386cb0", label="≤ 15 cm, ≤ 5° (Tight Pure-ML)")
    for bar in list(b1) + list(b2):
        h = bar.get_height()
        axes[0].text(bar.get_x() + bar.get_width() / 2, h + 1.0, f"{h:.1f}%", ha="center", fontsize=8)
    axes[0].set_xticks(x)
    axes[0].set_xticklabels(labels, fontsize=8.5)
    axes[0].set_ylim(0, 108)
    axes[0].set_ylabel("Real G1 Office Accuracy (%)")
    axes[0].set_title("Pure-ML Localization Progression on Real G1 Scans")
    axes[0].legend(fontsize=8, loc="lower right")
    axes[0].grid(axis="y", alpha=0.3)

    bars2 = axes[1].bar(x, med_cm, width=0.52, color=["#d95f02", "#7570b3", "#1b9e77", "#1b9e77", "#006d2c"])
    for bar in bars2:
        h = bar.get_height()
        axes[1].text(bar.get_x() + bar.get_width() / 2, h + 0.4, f"{h:.1f} cm", ha="center", fontsize=9, fontweight="bold")
    axes[1].set_xticks(x)
    axes[1].set_xticklabels(labels, fontsize=8.5)
    axes[1].set_ylim(0, max(med_cm) * 1.22)
    axes[1].set_ylabel("Median Position Error on Real G1 (cm)")
    axes[1].set_title("Learned Continuous Pose Refinement (Zero Hand-Coded ICP)")
    axes[1].grid(axis="y", alpha=0.3)

    plt.tight_layout()
    plt.savefig(MODEL_DIR / "multimodal_progression.png")
    plt.close(fig)
    return results


def main():
    d = np.load(REAL_BASE / "outputs/real_walk_360.npz")
    real_poses = d["poses_xyyaw"]
    sim = RealisticLidarSim(REAL_BASE / "scene-c3-close2/office.xml", REAL_BASE / "outputs/realistic_lidar_model.npz")
    dino = timm.create_model("vit_small_patch14_dinov2.lvd142m", pretrained=True, dynamic_img_size=True).cuda().eval()

    bank_poses, bank_ranges, valid_xy, bank_cls, bank_grid = build_or_load_multimodal_bank(sim, real_poses, dino)

    ckpt = torch.load(MODEL_DIR / "office_3dgs/office_3dgs.pt", weights_only=False)
    splat = OfficeGaussianSplat(np.zeros((ckpt["num_gaussians"], 3), np.float32),
                                np.full((ckpt["num_gaussians"], 3), 0.5, np.float32)).cuda()
    splat.load_state_dict(ckpt["state_dict"])
    splat.eval()

    datasets = generate_multimodal_training_data(sim, bank_poses, bank_ranges, valid_xy, bank_cls, bank_grid, splat, dino)
    model, s_mean, s_std, cal = train_multimodal_net(datasets, epochs=28)
    eval_on_real_walk(model, s_mean, s_std, cal, bank_poses, bank_ranges, bank_cls, bank_grid, dino)


if __name__ == "__main__":
    main()
