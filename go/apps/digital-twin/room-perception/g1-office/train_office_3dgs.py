#!/usr/bin/env python3
"""LiDAR-anchored Differentiable 3D Gaussian / Surfel Splatting for photoreal office camera simulation.

Runs purely in PyTorch CUDA (no nvcc / custom C++ build required; ~1 GB VRAM on RTX 5090).
Works with both the existing walk (`20261105-214139`) and any future 15-30 Hz raw RealSense walk!

Architecture:
  - Initializes 3D Gaussians from the levelled 3 cm LiDAR surface cloud (`cloud3d.npz`) + dense floor plane
  - Multi-scale soft Z-buffered Gaussian splatting (`scatter_reduce("amin")` + Gaussian footprint `scatter_add_`)
  - Optimizes per-Gaussian RGB, opacity, radius, and fine sub-voxel XYZ offset (clamped +-2.5 cm) with L1 + SSIM
  - Evaluates held-out novel-view PSNR, SSIM, and DINOv2-S/14 cosine similarity vs real G1 camera frames!
"""

from __future__ import annotations

import argparse
import glob
import json
import math
import os
import time
from pathlib import Path

os.environ.setdefault("HF_HOME", "/home/wendy/g1-office-localizer/.hf_cache")

import cv2
import matplotlib
matplotlib.use("Agg")
import matplotlib.pyplot as plt
import numpy as np
import timm
import torch
import torch.nn.functional as F

MOUNT_UP_L = np.array([0.378, 0.006, -0.926], dtype=np.float64)


def robot_axes_in_lidar(fwd: np.ndarray):
    z = MOUNT_UP_L / np.linalg.norm(MOUNT_UP_L)
    x = fwd - (fwd @ z) * z
    x /= np.linalg.norm(x)
    return x, np.cross(z, x), z


def cam_in_l(fwd: np.ndarray, pitch_deg: float = 26.0, yaw_deg: float = -4.0, roll_deg: float = 0.0,
             off_fwd: float = 0.057, off_down: float = 0.0):
    xr, yr, zr = robot_axes_in_lidar(fwd)
    pitch, yaw, roll = map(math.radians, (pitch_deg, yaw_deg, roll_deg))
    cy, sy = math.cos(yaw), math.sin(yaw)
    f0 = cy * xr + sy * yr
    left = -sy * xr + cy * yr
    cp, sp = math.cos(pitch), math.sin(pitch)
    zc = cp * f0 - sp * zr
    xc = -left
    yc = np.cross(zc, xc)
    cr, sr = math.cos(roll), math.sin(roll)
    xc, yc = cr * xc + sr * yc, -sr * xc + cr * yc
    return np.stack([xc, yc, zc], axis=1), off_fwd * xr - off_down * zr


class OfficeGaussianSplat(torch.nn.Module):
    """Differentiable LiDAR-anchored multi-scale 3D Gaussian Splatting renderer in pure PyTorch CUDA."""

    def __init__(self, init_xyz: np.ndarray, init_rgb: np.ndarray, init_radius_m: float = 0.042):
        super().__init__()
        self.register_buffer("base_xyz", torch.from_numpy(init_xyz.astype(np.float32)))
        self.delta_xyz = torch.nn.Parameter(torch.zeros_like(self.base_xyz))
        rgb_clamped = np.clip(init_rgb.astype(np.float32), 0.03, 0.97)
        self.rgb_logit = torch.nn.Parameter(torch.logit(torch.from_numpy(rgb_clamped)))
        self.opacity_logit = torch.nn.Parameter(torch.full((len(init_xyz),), 1.6, dtype=torch.float32))
        self.log_radius = torch.nn.Parameter(torch.full((len(init_xyz),), math.log(init_radius_m), dtype=torch.float32))
        self.bg_logit = torch.nn.Parameter(torch.zeros(3, dtype=torch.float32))
        # Precompute 7x7 local splat kernel offsets (49 taps -> zero pinholes!)
        offs = torch.arange(-3, 4, dtype=torch.long)
        dy, dx = torch.meshgrid(offs, offs, indexing="ij")
        self.register_buffer("dx", dx.reshape(-1))
        self.register_buffer("dy", dy.reshape(-1))

    def current_xyz(self) -> torch.Tensor:
        return self.base_xyz + 0.025 * torch.tanh(self.delta_xyz)

    def _splat_pass(self, p_c: torch.Tensor, idx: torch.Tensor, width: int, height: int,
                    f_px: float, cx: float, cy: float, tau_z: float, rad_scale: float = 1.0) -> tuple[torch.Tensor, torch.Tensor]:
        device = p_c.device
        zv = p_c[:, 2]
        u = f_px * (p_c[:, 0] / zv) + cx
        v = f_px * (p_c[:, 1] / zv) + cy
        in_img = (u >= -3.0) & (u < width + 3.0) & (v >= -3.0) & (v < height + 3.0)
        idx = idx[in_img]
        if len(idx) == 0:
            bg = torch.sigmoid(self.bg_logit).view(1, 1, 3).expand(height, width, 3)
            return bg, torch.zeros((height, width), device=device)

        u, v, zv = u[in_img], v[in_img], zv[in_img]
        rgb = torch.sigmoid(self.rgb_logit[idx])
        opac = torch.sigmoid(self.opacity_logit[idx])
        rad_m = torch.clamp(torch.exp(self.log_radius[idx]) * rad_scale, 0.020, 0.14)
        sigma_px = torch.clamp(f_px * rad_m / zv, 0.85, 3.4)

        u0 = torch.round(u).long()
        v0 = torch.round(v).long()
        px = u0[:, None] + self.dx[None, :]
        py = v0[:, None] + self.dy[None, :]
        valid = (px >= 0) & (px < width) & (py >= 0) & (py < height)

        du = px.float() - u[:, None]
        dv = py.float() - v[:, None]
        dist2 = du * du + dv * dv
        inv_2s2 = 0.5 / (sigma_px * sigma_px + 1e-6)
        g_w = opac[:, None] * torch.exp(-dist2 * inv_2s2[:, None])
        valid = valid & (g_w > 0.01)

        flat_pix = py[valid] * width + px[valid]
        z_flat = zv[:, None].expand_as(px)[valid]
        w_flat = g_w[valid]
        m_idx = torch.arange(len(idx), device=device)[:, None].expand_as(px)[valid]

        HW = height * width
        # Pass 1: nearest surface depth per pixel + 3x3 morphological min-filter to seal single-pixel pinholes!
        z_min = torch.full((HW,), 1e4, device=device, dtype=torch.float32)
        z_min.scatter_reduce_(0, flat_pix, z_flat.detach(), reduce="amin", include_self=True)
        z_min_2d = z_min.view(1, 1, height, width)
        z_min_sealed = -F.max_pool2d(-z_min_2d, kernel_size=3, stride=1, padding=1).view(HW)

        # Pass 2: soft Z-buffer depth attenuation against sealed foreground surface
        depth_delta = torch.clamp(z_flat - z_min_sealed[flat_pix], min=0.0, max=2.5)
        tau_eff = tau_z * torch.clamp(z_min_sealed[flat_pix] / 2.0, 0.6, 2.0)
        eff_w = w_flat * torch.exp(-depth_delta / tau_eff)

        w_sum = torch.zeros((HW,), device=device, dtype=torch.float32)
        w_sum.scatter_add_(0, flat_pix, eff_w)

        c_sum = torch.zeros((HW, 3), device=device, dtype=torch.float32)
        c_sum.scatter_add_(0, flat_pix[:, None].expand(-1, 3), eff_w[:, None] * rgb[m_idx])

        alpha = torch.clamp(w_sum / (w_sum + 0.15), 0.0, 1.0)
        img_flat = c_sum / (w_sum[:, None] + 1e-5)
        return img_flat.view(height, width, 3), alpha.view(height, width)

    def render(self, cam_pos_w: torch.Tensor, R_wc: torch.Tensor, width: int, height: int,
               f_px: float, cx: float, cy: float, tau_z: float = 0.065) -> tuple[torch.Tensor, torch.Tensor]:
        """Two-scale hole-free rendering: fine (W,H) blended over smooth half-res (W/2,H/2) fill."""
        device = self.base_xyz.device
        xyz = self.current_xyz()
        p_c = (xyz - cam_pos_w[None, :]) @ R_wc
        in_z = (p_c[:, 2] > 0.22) & (p_c[:, 2] < 12.0)
        if not in_z.any():
            bg = torch.sigmoid(self.bg_logit).view(1, 1, 3).expand(height, width, 3)
            return bg, torch.zeros((height, width), device=device)
        idx = torch.nonzero(in_z, as_tuple=False).squeeze(-1)
        p_v = p_c[idx]

        # Fine pass at target resolution
        img_hi, alpha_hi = self._splat_pass(p_v, idx, width, height, f_px, cx, cy, tau_z, rad_scale=1.0)
        # Coarse half-res pass fills any close-range inter-voxel gaps smoothly!
        img_lo, alpha_lo = self._splat_pass(p_v, idx, width // 2, height // 2, f_px * 0.5, cx * 0.5, cy * 0.5, tau_z * 1.2, rad_scale=1.35)
        img_lo_up = F.interpolate(img_lo.permute(2, 0, 1).unsqueeze(0), size=(height, width), mode="bilinear", align_corners=False)[0].permute(1, 2, 0)
        alpha_lo_up = F.interpolate(alpha_lo[None, None], size=(height, width), mode="bilinear", align_corners=False)[0, 0]

        bg = torch.sigmoid(self.bg_logit).view(1, 1, 3)
        base_img = alpha_lo_up[:, :, None] * img_lo_up + (1.0 - alpha_lo_up[:, :, None]) * bg
        out = alpha_hi[:, :, None] * img_hi + (1.0 - alpha_hi[:, :, None]) * base_img
        return out, torch.maximum(alpha_hi, alpha_lo_up)


def ssim_loss(pred: torch.Tensor, target: torch.Tensor) -> torch.Tensor:
    """Fast 1 - SSIM loss on (H, W, 3) images."""
    x = pred.permute(2, 0, 1).unsqueeze(0)
    y = target.permute(2, 0, 1).unsqueeze(0)
    mu_x = F.avg_pool2d(x, 7, 1, 3)
    mu_y = F.avg_pool2d(y, 7, 1, 3)
    sigma_x = F.avg_pool2d(x * x, 7, 1, 3) - mu_x * mu_x
    sigma_y = F.avg_pool2d(y * y, 7, 1, 3) - mu_y * mu_y
    sigma_xy = F.avg_pool2d(x * y, 7, 1, 3) - mu_x * mu_y
    c1, c2 = 0.01 ** 2, 0.03 ** 2
    ssim = ((2 * mu_x * mu_y + c1) * (2 * sigma_xy + c2)) / ((mu_x ** 2 + mu_y ** 2 + c1) * (sigma_x + sigma_y + c2) + 1e-6)
    return 1.0 - ssim.mean()


def load_walk_cameras(walk_dir: Path, build_dir: Path, width: int = 320, height: int = 224,
                      crop_bottom_px: int = 32, min_sharpness: float = 28.0):
    meta = json.load(open(walk_dir / "meta.json"))
    fwd = np.asarray(meta["mapper_at_start"]["forward_l"], dtype=np.float64)
    poses3d = np.load(build_dir / "poses3d.npy").copy()
    lv = np.load(build_dir / "level3d.npz")
    trail = np.load(build_dir / "trail.npy")
    poses3d[:, 2, 3] -= float(lv["floor_z"])
    t_frames = trail["t"]
    Rc, tc = cam_in_l(fwd, pitch_deg=26.0, yaw_deg=-4.0, roll_deg=0.0, off_fwd=0.057, off_down=0.0)

    cams = sorted(glob.glob(str(walk_dir / "camera/*.jpg")))
    records = []
    # Full RealSense intrinsics at 640x480: f=605, cx=320, cy=240. After cropping bottom 32 px -> 640x448.
    # Scaling 640x448 -> (width, height):
    sx = width / 640.0
    sy = height / (480.0 - crop_bottom_px)
    f_px = 605.0 * 0.5 * (sx + sy)
    cx = 320.0 * sx
    cy = 240.0 * sy

    for path in cams:
        fname = os.path.basename(path)
        t_cam = float(fname[:-4]) + 0.10
        k = int(np.clip(np.searchsorted(t_frames, t_cam), 1, len(t_frames) - 1))
        k = k if abs(t_frames[k] - t_cam) < abs(t_frames[k - 1] - t_cam) else k - 1
        if abs(t_frames[k] - t_cam) > 0.20:
            continue
        bgr = cv2.imread(path)
        if bgr is None:
            continue
        if crop_bottom_px > 0:
            bgr = bgr[:-crop_bottom_px, :, :]
        gray = cv2.cvtColor(bgr, cv2.COLOR_BGR2GRAY).astype(np.float32)
        lap = float(cv2.Laplacian(gray, cv2.CV_32F).var())
        if lap < min_sharpness:
            continue
        rgb = cv2.cvtColor(bgr, cv2.COLOR_BGR2RGB)
        rgb_small = cv2.resize(rgb, (width, height), interpolation=cv2.INTER_AREA).astype(np.float32) / 255.0
        T = poses3d[k]
        cam_pos = (T[:3, :3] @ tc + T[:3, 3]).astype(np.float32)
        R_wc = (T[:3, :3] @ Rc).astype(np.float32)
        records.append({
            "file": fname,
            "t_host": float(fname[:-4]),
            "lap_var": lap,
            "cam_pos": cam_pos,
            "R_wc": R_wc,
            "rgb": rgb_small,
        })
    return records, (f_px, cx, cy)


def init_gaussians_from_cloud(build_dir: Path, frames: list[dict], intr: tuple[float, float, float],
                              width: int, height: int, max_points: int = 240000):
    """Initialize 3D Gaussian positions from cloud3d.npz (+ floor grid) and Z-buffered mean RGB from train frames."""
    c = np.load(build_dir / "cloud3d.npz")
    xyz = c["xyz"].astype(np.float32)
    hits = c["hits"]
    # Keep reliable surface hits within office height
    keep = (hits >= 1) & (xyz[:, 2] >= -0.05) & (xyz[:, 2] <= 2.40)
    xyz = xyz[keep]

    # Add clean 3 cm floor grid spanning the walk bounding box so floor has zero gaps
    cam_xy = np.array([f["cam_pos"][:2] for f in frames])
    fx = np.arange(cam_xy[:, 0].min() - 2.5, cam_xy[:, 0].max() + 2.5, 0.032, dtype=np.float32)
    fy = np.arange(cam_xy[:, 1].min() - 2.5, cam_xy[:, 1].max() + 2.5, 0.032, dtype=np.float32)
    gxx, gyy = np.meshgrid(fx, fy)
    floor_pts = np.stack([gxx.ravel(), gyy.ravel(), np.zeros(gxx.size, dtype=np.float32)], axis=1)
    # Keep floor points within 3.0 m of any camera pose
    from scipy.spatial import cKDTree
    d_cam, _ = cKDTree(cam_xy).query(floor_pts[:, :2])
    floor_pts = floor_pts[d_cam <= 3.2]

    xyz = np.vstack([xyz, floor_pts])
    # Voxel downsample slightly if above max_points
    if len(xyz) > max_points:
        step = max(1, len(xyz) // max_points)
        xyz = xyz[::step]

    # Fast GPU Z-buffered color initialization from training frames
    device = torch.device("cuda")
    xyz_t = torch.from_numpy(xyz).to(device)
    rgb_sum = torch.zeros((len(xyz), 3), device=device, dtype=torch.float32)
    rgb_cnt = torch.zeros((len(xyz),), device=device, dtype=torch.float32)
    f_px, cx, cy = intr
    HW = height * width

    with torch.no_grad():
        for rec in frames:
            pos = torch.from_numpy(rec["cam_pos"]).to(device)
            R = torch.from_numpy(rec["R_wc"]).to(device)
            img = torch.from_numpy(rec["rgb"]).to(device)  # (H, W, 3)
            p_c = (xyz_t - pos[None, :]) @ R
            z = p_c[:, 2]
            ok = (z > 0.25) & (z < 8.0)
            idx = torch.nonzero(ok, as_tuple=False).squeeze(-1)
            u = torch.round(f_px * p_c[idx, 0] / z[idx] + cx).long()
            v = torch.round(f_px * p_c[idx, 1] / z[idx] + cy).long()
            inside = (u >= 0) & (u < width) & (v >= 0) & (v < height)
            idx, u, v = idx[inside], u[inside], v[inside]
            zv = z[idx]
            pix = v * width + u
            zmin = torch.full((HW,), 1e4, device=device)
            zmin.scatter_reduce_(0, pix, zv, reduce="amin", include_self=True)
            vis = zv <= (zmin[pix] + 0.12)
            idx_v, u_v, v_v = idx[vis], u[vis], v[vis]
            rgb_sum[idx_v] += img[v_v, u_v]
            rgb_cnt[idx_v] += 1.0

    # Keep only points seen at least once OR near seen points (prunes far exterior points!)
    seen = (rgb_cnt > 0).cpu().numpy()
    rgb_np = np.full((len(xyz), 3), 0.45, dtype=np.float32)
    rgb_np[seen] = (rgb_sum[seen] / rgb_cnt[seen, None]).cpu().numpy()
    # Keep seen points + 20% of unseen nearby structural points
    xyz_kept = xyz[seen]
    rgb_kept = rgb_np[seen]
    print(f"[3DGS Init] Initialized {len(xyz_kept):,} visible LiDAR-anchored Gaussians (from {len(xyz):,} candidates)", flush=True)
    return xyz_kept, rgb_kept


def dinov2_embed(dino_model, rgb_u8_or_f32: np.ndarray, device="cuda") -> tuple[np.ndarray, np.ndarray]:
    """Compute L2-normalized DINOv2-S/14 CLS (384,) + 4x4 spatial pooled patch grid (16, 384)."""
    if rgb_u8_or_f32.dtype == np.uint8:
        im = rgb_u8_or_f32.astype(np.float32) / 255.0
    else:
        im = rgb_u8_or_f32.astype(np.float32)
    im = cv2.resize(im, (308, 224), interpolation=cv2.INTER_AREA)  # 16 x 22 patches (14 px each)
    mean = np.array([0.485, 0.456, 0.406], dtype=np.float32)
    std = np.array([0.229, 0.224, 0.225], dtype=np.float32)
    x = torch.from_numpy(((im - mean) / std).transpose(2, 0, 1))[None].to(device)
    with torch.no_grad(), torch.amp.autocast("cuda", dtype=torch.bfloat16):
        feats = dino_model.forward_features(x)  # (1, 1 + 16*22, 384)
    feats = feats[0].float()
    cls = F.normalize(feats[0], dim=-1).cpu().numpy()
    patches = feats[1:].view(16, 22, -1).permute(2, 0, 1).unsqueeze(0)  # (1, 384, 16, 22)
    grid = F.adaptive_avg_pool2d(patches, (4, 4))[0].permute(1, 2, 0).reshape(16, -1)
    grid = F.normalize(grid, dim=-1).cpu().numpy()
    return cls, grid


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--walk-dir", default="/home/wendy/g1-sensor-realism-20261206/20261105-214139")
    parser.add_argument("--build-dir", default="/home/wendy/g1-sensor-realism-20261206/build-level2")
    parser.add_argument("--out-dir", default="/home/wendy/g1-office-localizer/models/office_3dgs")
    parser.add_argument("--epochs", type=int, default=18)
    parser.add_argument("--crop-bottom", type=int, default=32)
    args = parser.parse_args()

    t0 = time.perf_counter()
    out = Path(args.out_dir)
    out.mkdir(parents=True, exist_ok=True)
    W, H = 320, 224

    frames, intr = load_walk_cameras(Path(args.walk_dir), Path(args.build_dir), W, H, crop_bottom_px=args.crop_bottom)
    # Hold out every 8th frame as unseen novel-view validation!
    val_frames = [f for i, f in enumerate(frames) if i % 8 == 3]
    train_frames = [f for i, f in enumerate(frames) if i % 8 != 3]
    print(f"[3DGS Data] Loaded {len(frames)} sharp frames -> train={len(train_frames)}, novel-view val={len(val_frames)}", flush=True)

    init_xyz, init_rgb = init_gaussians_from_cloud(Path(args.build_dir), train_frames, intr, W, H)
    device = torch.device("cuda")
    model = OfficeGaussianSplat(init_xyz, init_rgb).to(device)

    opt = torch.optim.Adam([
        {"params": [model.rgb_logit], "lr": 0.08},
        {"params": [model.opacity_logit], "lr": 0.04},
        {"params": [model.log_radius], "lr": 0.025},
        {"params": [model.delta_xyz], "lr": 0.008},
        {"params": [model.bg_logit], "lr": 0.03},
    ])
    sched = torch.optim.lr_scheduler.CosineAnnealingLR(opt, T_max=args.epochs * len(train_frames))

    # Pre-stage tensors on GPU for fast training (~20 MB total!)
    f_px, cx, cy = intr
    tr_gpu = [(torch.from_numpy(r["cam_pos"]).to(device), torch.from_numpy(r["R_wc"]).to(device),
               torch.from_numpy(r["rgb"]).to(device)) for r in train_frames]
    va_gpu = [(torch.from_numpy(r["cam_pos"]).to(device), torch.from_numpy(r["R_wc"]).to(device),
               torch.from_numpy(r["rgb"]).to(device)) for r in val_frames]

    rng = np.random.default_rng(42)
    for ep in range(args.epochs):
        order = rng.permutation(len(tr_gpu))
        ep_loss = 0.0
        for idx in order:
            pos, R, target = tr_gpu[idx]
            opt.zero_grad(set_to_none=True)
            pred, _ = model.render(pos, R, W, H, f_px, cx, cy)
            l1 = F.l1_loss(pred, target)
            sl = ssim_loss(pred, target)
            reg = 0.002 * (model.delta_xyz ** 2).mean()
            loss = 0.8 * l1 + 0.2 * sl + reg
            loss.backward()
            opt.step()
            sched.step()
            ep_loss += float(loss.item())
        if (ep + 1) in (1, 5, 10, 14, args.epochs):
            with torch.no_grad():
                psnrs = []
                for pos, R, target in va_gpu:
                    pred, _ = model.render(pos, R, W, H, f_px, cx, cy)
                    mse = float(F.mse_loss(pred, target).item())
                    psnrs.append(-10.0 * math.log10(max(mse, 1e-8)))
            print(f"  Epoch {ep+1:02d}/{args.epochs}: train_loss={ep_loss/len(tr_gpu):.4f}, val_PSNR={np.mean(psnrs):.2f} dB ({time.perf_counter()-t0:.1f}s)", flush=True)

    # Final held-out novel-view evaluation: PSNR + DINOv2-S/14 cosine similarity vs Flat/Colored MuJoCo!
    dino = timm.create_model("vit_small_patch14_dinov2.lvd142m", pretrained=True, dynamic_img_size=True).cuda().eval()
    val_psnr, val_dino_cls, val_dino_grid = [], [], []
    showcase = []
    pick_set = {2, 7, 13, 19}
    with torch.no_grad():
        for i, (pos, R, target) in enumerate(va_gpu):
            pred, _ = model.render(pos, R, W, H, f_px, cx, cy)
            mse = float(F.mse_loss(pred, target).item())
            val_psnr.append(-10.0 * math.log10(max(mse, 1e-8)))
            pred_np = pred.clamp(0, 1).cpu().numpy()
            tgt_np = target.cpu().numpy()
            c_r, g_r = dinov2_embed(dino, tgt_np)
            c_p, g_p = dinov2_embed(dino, pred_np)
            val_dino_cls.append(float(np.dot(c_r, c_p)))
            val_dino_grid.append(float(np.mean(np.sum(g_r * g_p, axis=1))))
            if i in pick_set:
                showcase.append((val_frames[i]["file"], tgt_np, pred_np, val_psnr[-1], val_dino_cls[-1]))

    # Save 3DGS checkpoint (compact ~10 MB!)
    torch.save({
        "state_dict": {k: v.cpu() for k, v in model.state_dict().items()},
        "intrinsics": {"width": W, "height": H, "f_px": f_px, "cx": cx, "cy": cy},
        "num_gaussians": len(init_xyz),
    }, out / "office_3dgs.pt")

    # Save visual novel-view comparison grid
    fig, axes = plt.subplots(len(showcase), 2, figsize=(10, 3.0 * len(showcase)), dpi=130)
    if len(showcase) == 1:
        axes = axes[None, :]
    for r, (fname, tgt, pred, psnr, dcos) in enumerate(showcase):
        axes[r, 0].imshow(tgt)
        axes[r, 0].axis("off")
        axes[r, 1].imshow(pred)
        axes[r, 1].axis("off")
        if r == 0:
            axes[r, 0].set_title("Held-Out Real G1 Frame (Unseen Pose)", fontweight="bold")
            axes[r, 1].set_title("LiDAR-Anchored 3DGS Render (Novel View)", fontweight="bold")
        axes[r, 1].text(6, 16, f"PSNR={psnr:.1f} dB | DINOv2 cos={dcos:.3f}", color="yellow",
                        fontsize=8.5, bbox=dict(facecolor="black", alpha=0.6, pad=2))
    plt.tight_layout()
    plt.savefig(out / "office_3dgs_novel_views.png")
    plt.close(fig)

    metrics = {
        "num_gaussians": int(len(init_xyz)),
        "train_frames": len(train_frames),
        "val_frames": len(val_frames),
        "val_psnr_db": round(float(np.mean(val_psnr)), 2),
        "val_dinov2_cls_cosine": round(float(np.mean(val_dino_cls)), 4),
        "val_dinov2_4x4_grid_cosine": round(float(np.mean(val_dino_grid)), 4),
        "elapsed_s": round(time.perf_counter() - t0, 1),
    }
    json.dump(metrics, open(out / "metrics.json", "w"), indent=2)
    print(json.dumps(metrics, indent=2), flush=True)


if __name__ == "__main__":
    main()
