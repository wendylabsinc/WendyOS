#!/usr/bin/env python3
"""Head-to-head sim-to-real benchmark of jo/world-model's 36->64->32->1 localization MLP on REAL G1 Mid-360 scans.

Compares on 1,118 real G1 office scans (`20261105-214139`):
  1. Geometric baselines from `lidar_scorer.py` (clipped_l1, trimmed_l1_80pct, inlier_fraction_20cm)
  2. StockSim-MLP: trained ONLY on synthetic scans from jo/world-model's stock corruption (3cm Gauss + 12% drop)
  3. RealisticSim-MLP: trained ONLY on synthetic scans from our data-calibrated RealisticLidarSim
  4. Real-SpatialSplit-MLP: trained on spatially disjoint real walk scans, tested on unseen spatial half
  5. Camera-bank comparison on the 258 real camera frames (Flat MuJoCo bank vs Colored+Optics bank)
"""

from __future__ import annotations

import json
import math
import os
import time
from pathlib import Path

os.environ.setdefault("MUJOCO_GL", "egl")

import cv2
import matplotlib
matplotlib.use("Agg")
import matplotlib.pyplot as plt
import mujoco
import numpy as np
import torch
from scipy.optimize import minimize

from build_realistic_sensors import (
    DIRS_360,
    RealisticLidarSim,
    camera_descriptor_8x8,
    cam_in_l,
    lidar_features_36,
    render_cam_pose,
    apply_realistic_realsense_optics,
)

BASE = Path("/home/wendy/g1-sensor-realism-20261206")
OUT = BASE / "outputs"

TOP_K = 32
POS_TOL = 0.30
YAW_TOL = math.radians(10.0)


def wrap_angle(a):
    return (a + np.pi) % (2.0 * np.pi) - np.pi


def pose_matches(cand_poses: np.ndarray, truth: np.ndarray, pos_tol=POS_TOL, yaw_tol=YAW_TOL) -> np.ndarray:
    dxy = np.linalg.norm(cand_poses[:, :2] - truth[:2], axis=1)
    dyaw = np.abs(wrap_angle(cand_poses[:, 2] - truth[2]))
    return (dxy <= pos_tol) & (dyaw <= yaw_tol)


def propose_candidates(observed: np.ndarray, bank_ranges: np.ndarray, masked: bool = True, top_k: int = TOP_K) -> np.ndarray:
    """Coarse retrieval over map bank using every 6th beam (60 beams), matching lidar_scorer.py."""
    obs_sub = observed[::6]
    bank_sub = bank_ranges[:, ::6]
    if masked:
        valid = obs_sub > 0
        if valid.sum() < 4:
            # Fallback to all valid beams
            valid_full = observed > 0
            if valid_full.sum() < 4:
                return np.arange(top_k, dtype=np.int32)
            diff = np.minimum(np.abs(bank_ranges[:, valid_full] - observed[valid_full]), 1.0).mean(axis=1)
        else:
            diff = np.minimum(np.abs(bank_sub[:, valid] - obs_sub[valid]), 1.0).mean(axis=1)
    else:
        # Exact unmasked formula in lidar_scorer.py (for diagnosing the bug when rings are missing!)
        diff = np.minimum(np.abs(bank_sub - obs_sub), 1.0).mean(axis=1)
    idx = np.argpartition(diff, top_k)[:top_k]
    return idx[np.argsort(diff[idx])].astype(np.int32)


def geometric_scores(observed: np.ndarray, expected: np.ndarray) -> np.ndarray:
    """Exact 3 geometric baselines from lidar_scorer.py: clipped_l1, trimmed_l1_80pct, inlier_fraction_20cm."""
    valid = observed > 0
    if valid.sum() < 4:
        return np.zeros((len(expected), 3), dtype=np.float32)
    residual = np.abs(expected[:, valid] - observed[valid])
    n80 = max(1, int(residual.shape[1] * 0.8))
    return np.stack([
        -np.minimum(residual, 1.0).mean(axis=1),
        -np.sort(residual, axis=1)[:, :n80].mean(axis=1),
        (residual < 0.20).mean(axis=1),
    ], axis=1).astype(np.float32)


def build_office_map_bank(sim: RealisticLidarSim, real_poses: np.ndarray):
    """Build a 0.30 m x 15 deg candidate pose bank covering the office walkable area."""
    t0 = time.perf_counter()
    boxes = np.load(BASE / "scene-c3-close2/boxes.npy")
    # Obstacles in 0.2..1.6 m height band (robot body clearance)
    low = boxes[:, 2] - boxes[:, 5]
    high = boxes[:, 2] + boxes[:, 5]
    obs = boxes[(high > 0.20) & (low < 1.60)]
    obs_xy = obs[:, :2]
    obs_h = obs[:, 3:5]

    x_min, x_max = float(real_poses[:, 0].min() - 0.9), float(real_poses[:, 0].max() + 0.9)
    y_min, y_max = float(real_poses[:, 1].min() - 0.9), float(real_poses[:, 1].max() + 0.9)
    xs = np.arange(math.floor(x_min / 0.30) * 0.30, x_max + 0.01, 0.30)
    ys = np.arange(math.floor(y_min / 0.30) * 0.30, y_max + 0.01, 0.30)
    yaws = np.arange(24, dtype=np.float64) * (2.0 * np.pi / 24.0) - np.pi

    valid_xy = []
    # Keep grid points within 1.5 m of the real walkable corridor AND at least 0.18 m clear of obstacle boxes
    trail_xy = real_poses[:, :2]
    for x in xs:
        for y in ys:
            if np.min(np.hypot(trail_xy[:, 0] - x, trail_xy[:, 1] - y)) > 1.5:
                continue
            dx = np.maximum(0.0, np.abs(obs_xy[:, 0] - x) - obs_h[:, 0])
            dy = np.maximum(0.0, np.abs(obs_xy[:, 1] - y) - obs_h[:, 1])
            if np.min(np.hypot(dx, dy)) < 0.18:
                continue
            valid_xy.append((x, y))

    bank_poses = np.array([(x, y, yaw) for x, y in valid_xy for yaw in yaws], dtype=np.float32)
    bank_ranges = np.zeros((len(bank_poses), 360), dtype=np.float32)
    for i, (x, y, yaw) in enumerate(bank_poses):
        bank_ranges[i] = sim.cast_ideal(float(x), float(y), float(yaw))

    print(f"[MapBank] {len(valid_xy)} xy cells x 24 yaws = {len(bank_poses)} candidate poses built in {time.perf_counter()-t0:.1f}s", flush=True)
    return bank_poses, bank_ranges, np.array(valid_xy, dtype=np.float32)


def make_mlp(dim: int = 36):
    return torch.nn.Sequential(
        torch.nn.Linear(dim, 64), torch.nn.ReLU(),
        torch.nn.Linear(64, 32), torch.nn.ReLU(),
        torch.nn.Linear(32, 1),
    )


def fit_platt_calibration(top_scores: np.ndarray, top_correct: np.ndarray) -> tuple[float, float]:
    """Exact Platt sigmoid calibration from jo/world-model."""
    s = np.asarray(top_scores, dtype=np.float64)
    y = np.asarray(top_correct, dtype=np.float64)

    def nll(params):
        scale, bias = params
        z = np.clip(scale * s + bias, -40.0, 40.0)
        p = 1.0 / (1.0 + np.exp(-z))
        return -float(np.mean(y * np.log(p + 1e-12) + (1.0 - y) * np.log(1.0 - p + 1e-12))) + 1e-4 * (scale ** 2 + bias ** 2)

    res = minimize(nll, x0=[1.0, 0.0], bounds=[(0.05, 20.0), (-20.0, 20.0)], method="L-BFGS-B")
    return float(res.x[0]), float(res.x[1])


def train_mlp(train_X, train_y, val_X, val_y, cal_X, cal_y, seed: int = 7, epochs: int = 45):
    """Train exact 36->64->32->1 MLP with class-balanced BCE + best-val checkpoint + Platt calibration."""
    torch.manual_seed(seed)
    np.random.seed(seed)
    device = torch.device("cuda" if torch.cuda.is_available() else "cpu")

    # Feature standardization on train split only
    flat_tr = train_X.reshape(-1, train_X.shape[-1])
    mean = flat_tr.mean(axis=0).astype(np.float32)
    std = np.maximum(flat_tr.std(axis=0), 1e-4).astype(np.float32)

    def norm(x):
        return (x - mean) / std

    X_tr = torch.from_numpy(norm(flat_tr)).to(device)
    y_tr = torch.from_numpy(train_y.reshape(-1).astype(np.float32)).to(device)
    X_val = torch.from_numpy(norm(val_X)).to(device)

    pos = float(y_tr.sum().item())
    neg = float(len(y_tr) - pos)
    pos_weight = torch.tensor([min(25.0, neg / max(pos, 1.0))], device=device)

    model = make_mlp(train_X.shape[-1]).to(device)
    opt = torch.optim.Adam(model.parameters(), lr=3e-3, weight_decay=1e-4)
    loss_fn = torch.nn.BCEWithLogitsLoss(pos_weight=pos_weight)

    best_val_acc = -1.0
    best_state = None
    bs = 1024
    N = len(X_tr)

    for ep in range(epochs):
        model.train()
        perm = torch.randperm(N, device=device)
        for i in range(0, N, bs):
            idx = perm[i : i + bs]
            opt.zero_grad()
            logits = model(X_tr[idx]).squeeze(-1)
            loss = loss_fn(logits, y_tr[idx])
            loss.backward()
            opt.step()
        model.eval()
        with torch.no_grad():
            v_logits = model(X_val).squeeze(-1).cpu().numpy()
            chosen = v_logits.argmax(axis=1)
            val_acc = float(val_y[np.arange(len(chosen)), chosen].mean())
            if val_acc > best_val_acc:
                best_val_acc = val_acc
                best_state = {k: v.cpu().clone() for k, v in model.state_dict().items()}

    model.load_state_dict(best_state)
    model.eval()
    with torch.no_grad():
        c_logits = model(torch.from_numpy(norm(cal_X)).to(device)).squeeze(-1).cpu().numpy()
    c_chosen = c_logits.argmax(axis=1)
    c_correct = cal_y[np.arange(len(c_chosen)), c_chosen]
    scale, bias = fit_platt_calibration(c_logits.max(axis=1), c_correct)
    return model.cpu(), mean, std, (scale, bias), best_val_acc


def score_mlp(model, mean, std, cal, X):
    with torch.no_grad():
        logits = model(torch.from_numpy((X - mean) / std)).squeeze(-1).numpy()
    scale, bias = cal
    conf = 1.0 / (1.0 + np.exp(-np.clip(logits.max(axis=1) * scale + bias, -40.0, 40.0)))
    return logits, conf


def evaluate_predictions(scores: np.ndarray, conf: np.ndarray, cand_poses: np.ndarray, truth_poses: np.ndarray) -> dict:
    chosen = scores.argmax(axis=1)
    pred = cand_poses[np.arange(len(chosen)), chosen]
    pos_err = np.linalg.norm(pred[:, :2] - truth_poses[:, :2], axis=1)
    yaw_err = np.degrees(np.abs(wrap_angle(pred[:, 2] - truth_poses[:, 2])))
    ok_strict = (pos_err <= POS_TOL) & (yaw_err <= 10.0)
    ok_grid = (pos_err <= 0.45) & (yaw_err <= 15.0)
    hi = conf >= 0.90
    return {
        "samples": int(len(pos_err)),
        "success_30cm_10deg": round(float(ok_strict.mean()), 4),
        "success_45cm_15deg": round(float(ok_grid.mean()), 4),
        "pos_median_m": round(float(np.median(pos_err)), 3),
        "pos_p90_m": round(float(np.quantile(pos_err, 0.90)), 3),
        "yaw_median_deg": round(float(np.median(yaw_err)), 2),
        "yaw_p90_deg": round(float(np.quantile(yaw_err, 0.90)), 2),
        "brier": round(float(np.mean((conf - ok_strict.astype(float)) ** 2)), 4),
        "conf90_coverage": round(float(hi.mean()), 4),
        "conf90_accuracy": round(float(ok_strict[hi].mean()), 4) if hi.any() else None,
        "conf90_wrong_count": int((hi & ~ok_strict).sum()),
    }


def generate_synthetic_dataset(sim: RealisticLidarSim, bank_poses, bank_ranges, valid_xy,
                               mode: str, n_train: int, n_val: int, n_cal: int, seed: int):
    """Generate spatially disjoint synthetic dataset on the office map using either stock or realistic LiDAR."""
    t0 = time.perf_counter()
    rng = np.random.default_rng(seed)
    # Spatial tile split (1.0 m tiles) to match jo/world-model's zero-leakage protocol
    tiles = sorted({(int(math.floor(x)), int(math.floor(y))) for x, y in valid_xy})
    rng_t = np.random.default_rng(seed + 1)
    rng_t.shuffle(tiles)
    n_t = len(tiles)
    split_tiles = {
        "train": set(tiles[: int(0.65 * n_t)]),
        "val": set(tiles[int(0.65 * n_t) : int(0.82 * n_t)]),
        "cal": set(tiles[int(0.82 * n_t) :]),
    }
    xy_by_split = {
        k: np.array([p for p in valid_xy if (int(math.floor(p[0])), int(math.floor(p[1]))) in s], dtype=np.float32)
        for k, s in split_tiles.items()
    }
    counts = {"train": n_train, "val": n_val, "cal": n_cal}
    profiles = ("clean", "noise", "foreground")
    out = {}
    for sp, count in counts.items():
        pts_pool = xy_by_split[sp]
        X = np.zeros((count, TOP_K, 36), dtype=np.float32)
        y = np.zeros((count, TOP_K), dtype=np.float32)
        cposes = np.zeros((count, TOP_K, 3), dtype=np.float32)
        truths = np.zeros((count, 3), dtype=np.float32)
        for i in range(count):
            base_xy = pts_pool[rng.integers(len(pts_pool))]
            x = float(base_xy[0] + rng.uniform(-0.14, 0.14))
            y_pos = float(base_xy[1] + rng.uniform(-0.14, 0.14))
            yaw = float(rng.uniform(-np.pi, np.pi))
            truth = np.array([x, y_pos, yaw], dtype=np.float32)
            if mode == "stock":
                obs = sim.sample_stock_sim(x, y_pos, yaw, rng, profiles[i % len(profiles)])
            else:
                obs = sim.sample_realistic(x, y_pos, yaw, rng, add_clutter_prob=0.30)
            cands = propose_candidates(obs, bank_ranges, masked=True, top_k=TOP_K)
            X[i] = lidar_features_36(obs, bank_ranges[cands])
            y[i] = pose_matches(bank_poses[cands], truth).astype(np.float32)
            cposes[i] = bank_poses[cands]
            truths[i] = truth
        out[sp] = (X, y, cposes, truths)
    recall = float(out["val"][1].any(axis=1).mean())
    print(f"[SynthData:{mode}] Generated train={n_train}, val={n_val}, cal={n_cal} in {time.perf_counter()-t0:.1f}s (val proposal_recall={recall:.3f})", flush=True)
    return out


def eval_camera_retrieval_realism():
    """Test how well 8x8 camera retrieval ranks real G1 camera frames against Flat MuJoCo vs Colored+Optics bank."""
    t0 = time.perf_counter()
    meta = json.load(open(BASE / "20261105-214139/meta.json"))
    fwd = np.asarray(meta["mapper_at_start"]["forward_l"], dtype=np.float64)
    poses3d = np.load(BASE / "build-level2/poses3d.npy").copy()
    lv = np.load(BASE / "build-level2/level3d.npz")
    trail = np.load(BASE / "build-level2/trail.npy")
    poses3d[:, 2, 3] -= float(lv["floor_z"])
    t_frames = trail["t"]
    Rc, tc = cam_in_l(fwd, pitch_deg=26.0, yaw_deg=-4.0, roll_deg=0.0, off_fwd=0.057, off_down=0.0)
    cam_recs = json.load(open(OUT / "camera_frame_records.json"))

    # Sample 80 real camera frames spanning the walk; render bank at those 80 poses in both flat & colored+optics
    idxs = np.linspace(2, len(cam_recs) - 3, 80, dtype=int)
    m_flat = mujoco.MjModel.from_xml_path(str(OUT / "office_flat_cam.xml"))
    d_flat = mujoco.MjData(m_flat)
    r_flat = mujoco.Renderer(m_flat, height=480, width=640)

    m_col = mujoco.MjModel.from_xml_path(str(OUT / "office_colored.xml"))
    d_col = mujoco.MjData(m_col)
    r_col = mujoco.Renderer(m_col, height=480, width=640)

    real_descs, flat_descs, col_descs, opt_descs, cam_xyyaw = [], [], [], [], []
    rng = np.random.default_rng(77)

    for idx in idxs:
        rec = cam_recs[idx]
        bgr = cv2.imread(str(BASE / "20261105-214139/camera" / rec["file"]))
        if bgr is None:
            continue
        real_rgb = cv2.cvtColor(bgr[:-32, :, :], cv2.COLOR_BGR2RGB)
        t_cam = rec["t_host"] + 0.10
        k = int(np.clip(np.searchsorted(t_frames, t_cam), 1, len(t_frames) - 1))
        k = k if abs(t_frames[k] - t_cam) < abs(t_frames[k - 1] - t_cam) else k - 1
        T = poses3d[k]
        cam_pos_w = T[:3, :3] @ tc + T[:3, 3]
        R_wc = T[:3, :3] @ Rc
        yaw = math.atan2(R_wc[1, 2], R_wc[0, 2])

        im_f = render_cam_pose(r_flat, m_flat, d_flat, cam_pos_w, R_wc)[:-32, :, :]
        im_c = render_cam_pose(r_col, m_col, d_col, cam_pos_w, R_wc)[:-32, :, :]
        im_o = apply_realistic_realsense_optics(im_c, rec["gyro_deg_s"] or 12.0, rng)

        real_descs.append(camera_descriptor_8x8(real_rgb))
        flat_descs.append(camera_descriptor_8x8(im_f))
        col_descs.append(camera_descriptor_8x8(im_c))
        opt_descs.append(camera_descriptor_8x8(im_o))
        cam_xyyaw.append([cam_pos_w[0], cam_pos_w[1], yaw])

    r_flat.close()
    r_col.close()

    real_descs = np.stack(real_descs)
    cam_xyyaw = np.array(cam_xyyaw, dtype=np.float32)

    # For each real query, rank the 80 bank poses by 8x8 RGB MSE (exact camera_only_scorer.py retrieval!)
    # Count top-1 and top-5 accuracy (within 0.60 m & 25 deg so adjacent walk frames count properly)
    res = {}
    for name, bank in [("stock_flat_mujoco", np.stack(flat_descs)),
                       ("colored_mujoco_clean", np.stack(col_descs)),
                       ("colored_plus_realistic_optics", np.stack(opt_descs))]:
        top1, top5, true_ranks = [], [], []
        for i in range(len(real_descs)):
            mse = np.mean((bank[:, :192] - real_descs[i, :192]) ** 2, axis=1)
            order = np.argsort(mse)
            # Check match within 0.60 m & 25 deg
            dxy = np.linalg.norm(cam_xyyaw[order, :2] - cam_xyyaw[i, :2], axis=1)
            dyaw = np.degrees(np.abs(wrap_angle(cam_xyyaw[order, 2] - cam_xyyaw[i, 2])))
            ok = (dxy <= 0.60) & (dyaw <= 25.0)
            top1.append(bool(ok[0]))
            top5.append(bool(ok[:5].any()))
            # Exact self-pose rank (1..80)
            true_ranks.append(int(np.flatnonzero(order == i)[0]) + 1)
        res[name] = {
            "queries": len(real_descs),
            "top1_match_60cm_25deg": round(float(np.mean(top1)), 4),
            "top5_match_60cm_25deg": round(float(np.mean(top5)), 4),
            "median_exact_pose_rank_of_80": round(float(np.median(true_ranks)), 1),
        }
    print(f"[CameraRetrieval] Done in {time.perf_counter()-t0:.1f}s: {res}", flush=True)
    return res


def main():
    t_all = time.perf_counter()
    d = np.load(OUT / "real_walk_360.npz")
    real_360 = d["real_360"]
    real_poses = d["poses_xyyaw"]
    F = len(real_360)

    sim = RealisticLidarSim(BASE / "scene-c3-close2/office.xml", OUT / "realistic_lidar_model.npz")
    bank_poses, bank_ranges, valid_xy = build_office_map_bank(sim, real_poses)

    # 1. Diagnose unmasked vs masked coarse proposal recall on REAL Mid-360 scans
    unmasked_hits, masked_hits = 0, 0
    real_X = np.zeros((F, TOP_K, 36), dtype=np.float32)
    real_y = np.zeros((F, TOP_K), dtype=np.float32)
    real_cposes = np.zeros((F, TOP_K, 3), dtype=np.float32)
    real_geo = np.zeros((F, TOP_K, 3), dtype=np.float32)

    for i in range(F):
        obs = real_360[i]
        truth = real_poses[i]
        c_unm = propose_candidates(obs, bank_ranges, masked=False, top_k=TOP_K)
        if pose_matches(bank_poses[c_unm], truth).any():
            unmasked_hits += 1
        cands = propose_candidates(obs, bank_ranges, masked=True, top_k=TOP_K)
        m = pose_matches(bank_poses[cands], truth)
        if m.any():
            masked_hits += 1
        real_X[i] = lidar_features_36(obs, bank_ranges[cands])
        real_y[i] = m.astype(np.float32)
        real_cposes[i] = bank_poses[cands]
        real_geo[i] = geometric_scores(obs, bank_ranges[cands])

    proposal_diag = {
        "real_frames": F,
        "unmasked_stock_propose_recall_top32": round(unmasked_hits / F, 4),
        "valid_masked_propose_recall_top32": round(masked_hits / F, 4),
    }
    print(f"[ProposalDiag] {proposal_diag}", flush=True)

    # 2. Geometric baselines on ALL 1,118 real scans (calibrated via 1st half -> evaluated on 2nd half & all)
    geo_results = {}
    for bi, bname in enumerate(["clipped_l1", "trimmed_l1_80pct", "inlier_fraction_20cm"]):
        s = real_geo[:, :, bi]
        # Fit Platt calibration on first 300 real frames just to inspect calibration
        ch_cal = s[:300].argmax(axis=1)
        sc, bi_c = fit_platt_calibration(s[:300].max(axis=1), real_y[:300][np.arange(300), ch_cal])
        conf = 1.0 / (1.0 + np.exp(-np.clip(s.max(axis=1) * sc + bi_c, -40.0, 40.0)))
        geo_results[bname] = evaluate_predictions(s, conf, real_cposes, real_poses)

    # 3. Train StockSim-MLP (zero real training scans) -> test on ALL 1,118 real scans
    stock_ds = generate_synthetic_dataset(sim, bank_poses, bank_ranges, valid_xy, "stock", 4500, 900, 900, seed=101)
    stock_model, stock_mean, stock_std, stock_cal, stock_val = train_mlp(
        stock_ds["train"][0], stock_ds["train"][1],
        stock_ds["val"][0], stock_ds["val"][1],
        stock_ds["cal"][0], stock_ds["cal"][1],
        seed=101,
    )
    stock_scores, stock_conf = score_mlp(stock_model, stock_mean, stock_std, stock_cal, real_X)
    stock_on_real = evaluate_predictions(stock_scores, stock_conf, real_cposes, real_poses)
    stock_on_real["in_domain_val_success"] = round(stock_val, 4)

    # 4. Train RealisticSim-MLP (zero real training scans!) -> test on ALL 1,118 real scans
    rsim_ds = generate_synthetic_dataset(sim, bank_poses, bank_ranges, valid_xy, "realistic", 4500, 900, 900, seed=202)
    rsim_model, rsim_mean, rsim_std, rsim_cal, rsim_val = train_mlp(
        rsim_ds["train"][0], rsim_ds["train"][1],
        rsim_ds["val"][0], rsim_ds["val"][1],
        rsim_ds["cal"][0], rsim_ds["cal"][1],
        seed=202,
    )
    rsim_scores, rsim_conf = score_mlp(rsim_model, rsim_mean, rsim_std, rsim_cal, real_X)
    rsim_on_real = evaluate_predictions(rsim_scores, rsim_conf, real_cposes, real_poses)
    rsim_on_real["in_domain_val_success"] = round(rsim_val, 4)

    # 5. Spatially disjoint real-data MLP upper bound (train on x > median_x, test on x <= median_x, and vice versa!)
    med_x = float(np.median(real_poses[:, 0]))
    fold_scores = np.zeros((F, TOP_K), dtype=np.float32)
    fold_conf = np.zeros(F, dtype=np.float32)
    for fold_mask in [real_poses[:, 0] > med_x, real_poses[:, 0] <= med_x]:
        tr_idx = np.flatnonzero(fold_mask)
        te_idx = np.flatnonzero(~fold_mask)
        # Split train side into train (70%) / val (15%) / cal (15%)
        n_tr = len(tr_idx)
        a, b = int(0.70 * n_tr), int(0.85 * n_tr)
        m_r, mu_r, sd_r, cal_r, _ = train_mlp(
            real_X[tr_idx[:a]], real_y[tr_idx[:a]],
            real_X[tr_idx[a:b]], real_y[tr_idx[a:b]],
            real_X[tr_idx[b:]], real_y[tr_idx[b:]],
            seed=303, epochs=55,
        )
        sc_te, cf_te = score_mlp(m_r, mu_r, sd_r, cal_r, real_X[te_idx])
        fold_scores[te_idx] = sc_te
        fold_conf[te_idx] = cf_te
    real_upper = evaluate_predictions(fold_scores, fold_conf, real_cposes, real_poses)

    # 6. Camera retrieval comparison (Flat MuJoCo vs Colored+Optics on 80 real walk queries)
    cam_retrieval = eval_camera_retrieval_realism()

    # Save trained RealisticSim-MLP checkpoint for reuse
    torch.save({
        "state_dict": rsim_model.state_dict(),
        "mean": rsim_mean,
        "std": rsim_std,
        "calibration": {"scale": rsim_cal[0], "bias": rsim_cal[1]},
    }, OUT / "realistic_sim_mlp.pt")

    # Summary plot comparing all models on REAL G1 Mid-360 scans
    fig, axes = plt.subplots(1, 2, figsize=(13, 4.8), dpi=140)
    names = ["clipped_l1\n(baseline)", "inlier_20cm\n(baseline)", "StockSim MLP\n(0 real scans)", "RealisticSim MLP\n(0 real scans)", "Real-Trained MLP\n(spatial split)"]
    s30 = [
        geo_results["clipped_l1"]["success_30cm_10deg"] * 100,
        geo_results["inlier_fraction_20cm"]["success_30cm_10deg"] * 100,
        stock_on_real["success_30cm_10deg"] * 100,
        rsim_on_real["success_30cm_10deg"] * 100,
        real_upper["success_30cm_10deg"] * 100,
    ]
    s45 = [
        geo_results["clipped_l1"]["success_45cm_15deg"] * 100,
        geo_results["inlier_fraction_20cm"]["success_45cm_15deg"] * 100,
        stock_on_real["success_45cm_15deg"] * 100,
        rsim_on_real["success_45cm_15deg"] * 100,
        real_upper["success_45cm_15deg"] * 100,
    ]
    x = np.arange(len(names))
    w = 0.35
    b1 = axes[0].bar(x - w / 2, s30, width=w, color="#1b9e77", label="Strict (≤30 cm, ≤10°)")
    b2 = axes[0].bar(x + w / 2, s45, width=w, color="#7570b3", alpha=0.85, label="Grid-tol (≤45 cm, ≤15°)")
    for bar in list(b1) + list(b2):
        h = bar.get_height()
        axes[0].text(bar.get_x() + bar.get_width() / 2, h + 1.2, f"{h:.1f}%", ha="center", va="bottom", fontsize=7.5)
    axes[0].axhline(proposal_diag["valid_masked_propose_recall_top32"] * 100, color="gray", ls="--", lw=1.2,
                    label=f"Top-32 Retrieval Ceiling ({proposal_diag['valid_masked_propose_recall_top32']*100:.1f}%)")
    axes[0].set_xticks(x)
    axes[0].set_xticklabels(names, fontsize=8.5)
    axes[0].set_ylim(0, 105)
    axes[0].set_ylabel("Success Rate on 1,118 Real G1 Scans (%)")
    axes[0].set_title("Sim-to-Real LiDAR Localization (jo/world-model 36→64→32→1)")
    axes[0].legend(fontsize=8, loc="lower right")
    axes[0].grid(axis="y", alpha=0.3)

    # Panel 2: Calibration & safety (conf >= 0.90 coverage, accuracy, confident-wrong count)
    cal_names = ["StockSim MLP\n(0 real scans)", "RealisticSim MLP\n(0 real scans)", "Real-Trained MLP\n(spatial split)"]
    cov = [stock_on_real["conf90_coverage"] * 100, rsim_on_real["conf90_coverage"] * 100, real_upper["conf90_coverage"] * 100]
    acc = [(stock_on_real["conf90_accuracy"] or 0) * 100, (rsim_on_real["conf90_accuracy"] or 0) * 100, (real_upper["conf90_accuracy"] or 0) * 100]
    wrongs = [stock_on_real["conf90_wrong_count"], rsim_on_real["conf90_wrong_count"], real_upper["conf90_wrong_count"]]
    xc = np.arange(len(cal_names))
    c1 = axes[1].bar(xc - w / 2, cov, width=w, color="#e6ab02", label="Conf ≥ 0.90 Coverage (%)")
    c2 = axes[1].bar(xc + w / 2, acc, width=w, color="#1b9e77", label="Conf ≥ 0.90 Accuracy (%)")
    for i, (bar1, bar2) in enumerate(zip(c1, c2)):
        axes[1].text(bar1.get_x() + bar1.get_width() / 2, bar1.get_height() + 1.5, f"{cov[i]:.1f}%", ha="center", fontsize=8)
        axes[1].text(bar2.get_x() + bar2.get_width() / 2, bar2.get_height() + 1.5, f"{acc[i]:.1f}%\n({wrongs[i]} wrong)", ha="center", fontsize=8)
    axes[1].set_xticks(xc)
    axes[1].set_xticklabels(cal_names, fontsize=9)
    axes[1].set_ylim(0, 112)
    axes[1].set_ylabel("Percentage (%)")
    axes[1].set_title("Calibrated Safety on Real Scans (threshold = 0.90)")
    axes[1].legend(fontsize=8, loc="lower right")
    axes[1].grid(axis="y", alpha=0.3)

    plt.tight_layout()
    plt.savefig(OUT / "sim2real_localization_benchmark.png")
    plt.close(fig)

    report = {
        "proposal_diagnostics": proposal_diag,
        "geometric_baselines_on_real": geo_results,
        "stock_sim_mlp_on_real": stock_on_real,
        "realistic_sim_mlp_on_real": rsim_on_real,
        "real_spatial_split_mlp_upper_bound": real_upper,
        "camera_retrieval_on_real": cam_retrieval,
        "elapsed_s": round(time.perf_counter() - t_all, 1),
    }
    json.dump(report, open(OUT / "sim2real_benchmark.json", "w"), indent=2)
    print(json.dumps(report, indent=2))


if __name__ == "__main__":
    main()
