#!/usr/bin/env python3
"""Standalone pure-ML Camera (DINOv2-S/14) + LiDAR (Circular CNN + Continuous Regressor) Office Localizer.

Zero dependency on WendyOS / jo/world-model / MuJoCo at inference time!
Inputs:
  - Raw Mid-360 XYZ points (N, 3) in LiDAR frame (or robot-level frame) + optional IMU (roll, pitch) deg
    OR pre-binned 360-beam scan
  - Optional head RealSense RGB image (H, W, 3) uint8 or JPEG bytes
Output:
  - Continuous (x, y, yaw) in office map frame, Platt-calibrated confidence [0..1], status ("localized"|"abstain")
"""

from __future__ import annotations

import math
import os
import time
from pathlib import Path
from typing import Any

os.environ.setdefault("HF_HOME", "/home/wendy/g1-office-localizer/.hf_cache")

import cv2
import numpy as np
import timm
import torch
import torch.nn as nn
import torch.nn.functional as F

RING_ELEVS_DEG = np.array([-30.0, -15.0, 0.0, 15.0, 30.0], dtype=np.float64)
AZ_BINS = 72
# Default Unitree G1 NX2 Mid-360 factory mount axes (from walk 20261105-214139 meta.json)
DEFAULT_MOUNT_UP_L = np.array([0.378, 0.006, -0.926], dtype=np.float64)
DEFAULT_FORWARD_L = np.array([0.92186176, -0.02565130, 0.38666898], dtype=np.float64)


def wrap_angle(a):
    return (a + np.pi) % (2.0 * np.pi) - np.pi


def default_lidar_to_robot_matrix() -> np.ndarray:
    """3x3 matrix mapping raw Mid-360 LiDAR frame -> level robot body frame (X fwd, Y left, Z up)."""
    z = DEFAULT_MOUNT_UP_L / np.linalg.norm(DEFAULT_MOUNT_UP_L)
    x = DEFAULT_FORWARD_L - (DEFAULT_FORWARD_L @ z) * z
    x /= np.linalg.norm(x)
    y = np.cross(z, x)
    return np.stack([x, y, z], axis=0)


def euler_rp_matrix(roll_deg: float, pitch_deg: float) -> np.ndarray:
    r, p = math.radians(roll_deg), math.radians(pitch_deg)
    cr, sr = math.cos(r), math.sin(r)
    cp, sp = math.cos(p), math.sin(p)
    return np.array([
        [cp, sp * sr, sp * cr],
        [0.0, cr, -sr],
        [-sp, cp * sr, cp * cr],
    ], dtype=np.float64)


def bin_xyz_to_360(xyz: np.ndarray, in_lidar_frame: bool = True,
                   imu_roll_deg: float = 0.0, imu_pitch_deg: float = 0.0,
                   elev_half_deg: float = 4.0) -> np.ndarray:
    """Convert raw 3D Mid-360 point cloud (N, 3) meters -> 360-beam (5 rings x 72 az) scan."""
    pts = np.asarray(xyz, dtype=np.float64)
    if pts.ndim != 2 or pts.shape[1] != 3 or len(pts) == 0:
        return np.zeros(360, dtype=np.float32)
    r = np.linalg.norm(pts, axis=1)
    ok = (r > 0.35) & (r < 15.0)
    pts, r = pts[ok], r[ok]
    if len(pts) == 0:
        return np.zeros(360, dtype=np.float32)
    if in_lidar_frame:
        R_rl = default_lidar_to_robot_matrix()
        pts = pts @ R_rl.T
    if abs(imu_roll_deg) > 1e-3 or abs(imu_pitch_deg) > 1e-3:
        R_level = euler_rp_matrix(imu_roll_deg, imu_pitch_deg)
        pts = pts @ R_level.T

    az = np.arctan2(pts[:, 1], pts[:, 0])
    el = np.degrees(np.arcsin(np.clip(pts[:, 2] / r, -1.0, 1.0)))
    az_idx = np.floor(((az + np.pi) / (2.0 * np.pi)) * AZ_BINS + 0.5).astype(np.int32) % AZ_BINS

    scan = np.zeros(360, dtype=np.float32)
    for ri, tel in enumerate(RING_ELEVS_DEG):
        m = np.abs(el - tel) <= elev_half_deg
        if not m.any():
            continue
        bins, ds = az_idx[m], r[m]
        order = np.argsort(bins)
        bs, dss = bins[order], ds[order]
        uniq, starts, counts = np.unique(bs, return_index=True, return_counts=True)
        for u, s, c in zip(uniq, starts, counts):
            scan[ri * AZ_BINS + u] = float(np.median(dss[s : s + c]))
    return scan


def lidar_features_36(observed: np.ndarray, expected: np.ndarray) -> np.ndarray:
    expected = np.atleast_2d(expected)
    valid = observed > 0
    if valid.sum() < 12:
        return np.zeros((len(expected), 36), dtype=np.float32)
    residual = expected[:, valid] - observed[valid]
    absolute = np.abs(residual)
    cols = [
        np.full(len(expected), valid.mean()),
        (expected[:, valid] == 0).mean(axis=1),
    ]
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


def make_lidar_grid(observed: np.ndarray, expected_batch: np.ndarray) -> np.ndarray:
    K = len(expected_batch)
    obs = observed.reshape(1, 5, 72)
    exp = expected_batch.reshape(K, 5, 72)
    grid = np.empty((K, 3, 5, 72), dtype=np.float32)
    grid[:, 0] = np.where((obs > 0) & (exp > 0), np.clip(exp - obs, -1.5, 1.5), 0.0)
    grid[:, 1] = (obs > 0).astype(np.float32)
    grid[:, 2] = (exp > 0).astype(np.float32)
    return grid


def dino_visual_features(q_cls: np.ndarray | None, q_grid: np.ndarray | None,
                         bank_cls: np.ndarray, bank_grid: np.ndarray, cand_idx: np.ndarray,
                         ood_min_cos: float = 0.20) -> tuple[np.ndarray, bool]:
    """Compute 24 semantic DINOv2 features; automatically gates out OOD/unseen camera angles."""
    K = len(cand_idx)
    out = np.zeros((K, 24), dtype=np.float32)
    if q_cls is None or q_grid is None:
        return out, False
    b_cls = bank_cls[cand_idx].astype(np.float32)
    b_grid = bank_grid[cand_idx].astype(np.float32)
    cls_cos = b_cls @ q_cls.astype(np.float32)
    patch_cos = np.einsum("kpd,pd->kp", b_grid, q_grid.astype(np.float32))
    p_mean = patch_cos.mean(axis=1)
    comb = 0.5 * cls_cos + 0.5 * p_mean
    # Camera OOD guard: if best visual match across all 64 candidates is very low (e.g. unseen angle / different pitch),
    # fall back cleanly to LiDAR-only features instead of injecting noise!
    if float(np.max(comb)) < ood_min_cos:
        return out, False
    rel_z = (comb - comb.mean()) / (comb.std() + 1e-4)

    out[:, 0] = 1.0
    out[:, 1] = cls_cos
    out[:, 2:18] = patch_cos
    out[:, 18] = p_mean
    out[:, 19] = patch_cos.std(axis=1)
    out[:, 20] = patch_cos.min(axis=1)
    out[:, 21] = patch_cos.max(axis=1)
    out[:, 22] = np.quantile(patch_cos, 0.75, axis=1)
    out[:, 23] = np.clip(rel_z, -4.0, 4.0)
    return out, True


class CircularConvBlock(nn.Module):
    def __init__(self, c_in: int, c_out: int, k_az: int = 5, stride_az: int = 1):
        super().__init__()
        self.pad_az = k_az // 2
        self.conv = nn.Conv2d(c_in, c_out, kernel_size=(3, k_az), stride=(1, stride_az), padding=(1, 0))
        self.bn = nn.BatchNorm2d(c_out)

    def forward(self, x: torch.Tensor) -> torch.Tensor:
        x = F.pad(x, (self.pad_az, self.pad_az, 0, 0), mode="circular")
        return F.gelu(self.bn(self.conv(x)))


class MultimodalOfficeLocalizerNet(nn.Module):
    def __init__(self, stats_dim: int = 36, vis_dim: int = 24):
        super().__init__()
        self.conv1 = CircularConvBlock(3, 24, k_az=5, stride_az=2)
        self.conv2 = CircularConvBlock(24, 48, k_az=5, stride_az=2)
        self.conv3 = CircularConvBlock(48, 64, k_az=3, stride_az=1)
        self.lidar_proj = nn.Sequential(nn.Linear(64 * 4 + 64, 96), nn.LayerNorm(96), nn.GELU())
        self.stats_enc = nn.Sequential(nn.Linear(stats_dim, 64), nn.LayerNorm(64), nn.GELU())
        self.vis_enc = nn.Sequential(nn.Linear(vis_dim, 48), nn.LayerNorm(48), nn.GELU(), nn.Linear(48, 32), nn.GELU())
        self.trunk = nn.Sequential(
            nn.Linear(96 + 64 + 32, 128), nn.LayerNorm(128), nn.GELU(),
            nn.Dropout(0.10), nn.Linear(128, 64), nn.GELU(),
        )
        self.score_head = nn.Linear(64, 1)
        self.delta_head = nn.Sequential(nn.Linear(64 + 96, 64), nn.GELU(), nn.Linear(64, 3))

    def forward(self, grid: torch.Tensor, stats: torch.Tensor, vis: torch.Tensor):
        h = self.conv3(self.conv2(self.conv1(grid)))
        l_emb = self.lidar_proj(torch.cat([h.mean(dim=(2, 3)), F.adaptive_avg_pool2d(h, (1, 4)).flatten(1)], dim=1))
        fused = self.trunk(torch.cat([l_emb, self.stats_enc(stats), self.vis_enc(vis)], dim=1))
        logit = self.score_head(fused).squeeze(-1)
        raw_d = self.delta_head(torch.cat([fused, l_emb], dim=1))
        return logit, torch.cat([0.35 * torch.tanh(raw_d[:, :2]), 0.30 * torch.tanh(raw_d[:, 2:3])], dim=1)


class OfficeLocalizer:
    """Production wrapper for Camera + LiDAR office localization."""

    def __init__(self, model_dir: str | Path = "/home/wendy/g1-office-localizer/models",
                 device: str | None = None, enable_camera: bool = True):
        self.model_dir = Path(model_dir)
        self.device = torch.device(device or ("cuda" if torch.cuda.is_available() else "cpu"))
        self.enable_camera = enable_camera

        bank = np.load(self.model_dir / "office_multimodal_bank.npz")
        self.bank_poses = bank["poses"].astype(np.float32)
        self.bank_ranges = bank["ranges"].astype(np.float32)
        self.bank_cls = bank["dino_cls"]
        self.bank_grid = bank["dino_grid"]

        ckpt = torch.load(self.model_dir / "multimodal_office_localizer.pt", map_location="cpu", weights_only=False)
        self.top_k = int(ckpt.get("top_k", 64))
        self.stats_mean = ckpt["stats_mean"].astype(np.float32)
        self.stats_std = ckpt["stats_std"].astype(np.float32)
        cal = ckpt["calibration"]
        self.cal_w_logit = float(cal.get("w_logit", cal.get("scale", 1.0)))
        self.cal_w_margin = float(cal.get("w_margin", 0.0))
        self.cal_bias = float(cal["bias"])

        self.net = MultimodalOfficeLocalizerNet().to(self.device)
        self.net.load_state_dict(ckpt["state_dict"])
        self.net.eval()

        self.dino = None
        if enable_camera:
            self.dino = timm.create_model("vit_small_patch14_dinov2.lvd142m", pretrained=True,
                                          dynamic_img_size=True).to(self.device).eval()

    def _embed_camera(self, camera_rgb: np.ndarray | bytes | None) -> tuple[np.ndarray | None, np.ndarray | None]:
        if camera_rgb is None or self.dino is None:
            return None, None
        if isinstance(camera_rgb, (bytes, bytearray)):
            arr = np.frombuffer(camera_rgb, dtype=np.uint8)
            bgr = cv2.imdecode(arr, cv2.IMREAD_COLOR)
            if bgr is None:
                return None, None
            rgb = cv2.cvtColor(bgr, cv2.COLOR_BGR2RGB)
        else:
            rgb = np.asarray(camera_rgb)
        im = cv2.resize(rgb.astype(np.float32) / (255.0 if rgb.dtype == np.uint8 else 1.0),
                        (308, 224), interpolation=cv2.INTER_AREA)
        mean = np.array([0.485, 0.456, 0.406], dtype=np.float32)
        std = np.array([0.229, 0.224, 0.225], dtype=np.float32)
        x = torch.from_numpy(((im - mean) / std).transpose(2, 0, 1))[None].to(self.device)
        with torch.no_grad():
            if self.device.type == "cuda":
                with torch.amp.autocast("cuda", dtype=torch.bfloat16):
                    feats = self.dino.forward_features(x)
            else:
                feats = self.dino.forward_features(x)
        feats = feats[0].float()
        cls = F.normalize(feats[0], dim=-1).cpu().numpy()
        patches = feats[1:].view(16, 22, -1).permute(2, 0, 1).unsqueeze(0)
        grid = F.normalize(F.adaptive_avg_pool2d(patches, (4, 4))[0].permute(1, 2, 0).reshape(16, -1), dim=-1).cpu().numpy()
        return cls, grid

    def _propose(self, scan_360: np.ndarray) -> np.ndarray:
        valid = scan_360 > 0
        if valid.sum() < 12:
            return np.arange(self.top_k, dtype=np.int32)
        diff = np.minimum(np.abs(self.bank_ranges[:, valid] - scan_360[valid]), 1.0).mean(axis=1)
        idx = np.argpartition(diff, self.top_k)[: self.top_k]
        return idx[np.argsort(diff[idx])].astype(np.int32)

    def localize(self, scan_360: np.ndarray | None = None, lidar_xyz: np.ndarray | None = None,
                 in_lidar_frame: bool = True, imu_roll_deg: float = 0.0, imu_pitch_deg: float = 0.0,
                 camera_rgb: np.ndarray | bytes | None = None,
                 confidence_threshold: float = 0.90) -> dict[str, Any]:
        t0 = time.perf_counter()
        if scan_360 is None:
            if lidar_xyz is None:
                raise ValueError("Provide either scan_360 or lidar_xyz")
            scan_360 = bin_xyz_to_360(lidar_xyz, in_lidar_frame=in_lidar_frame,
                                      imu_roll_deg=imu_roll_deg, imu_pitch_deg=imu_pitch_deg)
        else:
            scan_360 = np.asarray(scan_360, dtype=np.float32)

        valid_beams = int((scan_360 > 0).sum())
        if valid_beams < 20:
            return {
                "status": "abstain",
                "reason": "insufficient_lidar_beams",
                "valid_beams": valid_beams,
                "confidence": 0.0,
                "latency_ms": round((time.perf_counter() - t0) * 1000.0, 2),
            }

        q_cls, q_grid = self._embed_camera(camera_rgb)
        cands = self._propose(scan_360)
        cp = self.bank_poses[cands]
        grid = make_lidar_grid(scan_360, self.bank_ranges[cands])
        stats = (lidar_features_36(scan_360, self.bank_ranges[cands]) - self.stats_mean) / self.stats_std
        vis, used_cam = dino_visual_features(q_cls, q_grid, self.bank_cls, self.bank_grid, cands)

        with torch.no_grad():
            lg, dp = self.net(
                torch.from_numpy(grid).to(self.device),
                torch.from_numpy(stats).to(self.device),
                torch.from_numpy(vis).to(self.device),
            )
            lg = lg.cpu().numpy()
            dp = dp.cpu().numpy()

        order = np.argsort(-lg)
        top = int(order[0])
        base = cp[top]
        delta = dp[top]
        cy, sy = math.cos(float(base[2])), math.sin(float(base[2]))
        x = float(base[0] + cy * delta[0] - sy * delta[1])
        y = float(base[1] + sy * delta[0] + cy * delta[1])
        yaw = float(wrap_angle(float(base[2]) + float(delta[2])))
        # Distinct runner-up margin + cluster posterior probability (resilient to cross-month moved furniture!)
        dxy = np.linalg.norm(cp[:, :2] - cp[top, :2], axis=1)
        dyaw = np.degrees(np.abs(wrap_angle(cp[:, 2] - cp[top, 2])))
        distinct = (dxy > 0.60) | (dyaw > 25.0)
        margin = float(lg[top] - np.max(lg[distinct])) if distinct.any() else 10.0
        probs = np.exp(lg - float(np.max(lg)))
        p_cluster = float(probs[~distinct].sum() / max(float(probs.sum()), 1e-9))
        z_cal = float(lg[top]) * self.cal_w_logit + margin * self.cal_w_margin + self.cal_bias
        platt_conf = float(1.0 / (1.0 + math.exp(-np.clip(z_cal, -40.0, 40.0))))
        # Use cluster posterior when top cluster unmistakably dominates every distinct spot in the room
        conf = max(platt_conf, p_cluster) if (margin >= 2.5 and float(lg[top]) > -3.5) else platt_conf

        top3 = []
        for idx_k in order[:3]:
            b = cp[idx_k]
            d = dp[idx_k]
            cb, sb = math.cos(float(b[2])), math.sin(float(b[2]))
            top3.append({
                "x": round(float(b[0] + cb * d[0] - sb * d[1]), 3),
                "y": round(float(b[1] + sb * d[0] + cb * d[1]), 3),
                "yaw_deg": round(math.degrees(float(wrap_angle(float(b[2]) + float(d[2])))), 1),
                "logit": round(float(lg[idx_k]), 3),
            })

        return {
            "status": "localized" if conf >= confidence_threshold else "abstain",
            "x": round(x, 4),
            "y": round(y, 4),
            "yaw": round(yaw, 4),
            "yaw_deg": round(math.degrees(yaw), 2),
            "confidence": round(conf, 4),
            "margin": round(margin, 3),
            "used_camera": used_cam,
            "valid_beams": valid_beams,
            "top_candidates": top3,
            "latency_ms": round((time.perf_counter() - t0) * 1000.0, 2),
        }

    def localize_multi(self, scans_360: list[np.ndarray], camera_rgb: np.ndarray | bytes | None = None,
                       confidence_threshold: float = 0.90) -> dict[str, Any]:
        """Standing/init localization across multiple 0.1 s LiDAR frames (e.g. 5-10 frames = 0.5-1.0 s)."""
        arr = np.stack([np.asarray(s, dtype=np.float32) for s in scans_360], axis=0)
        merged = np.zeros(360, dtype=np.float32)
        for b in range(360):
            vals = arr[:, b]
            vals = vals[vals > 0]
            if len(vals) > 0:
                merged[b] = float(np.median(vals))
        res = self.localize(scan_360=merged, camera_rgb=camera_rgb, confidence_threshold=confidence_threshold)
        res["frames_accumulated"] = len(scans_360)
        return res
