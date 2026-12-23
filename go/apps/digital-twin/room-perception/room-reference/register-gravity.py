#!/usr/bin/env python3
"""Offline floor-constrained SfM/Hesai candidate search; no calibration activation.

Image-up is only a loose plane-search prior, never measured gravity. Plane fits,
registration and ranking use training blocks; withheld geometry is only scored.
"""
import argparse
import importlib.util
import json
import pathlib
import time

import numpy as np
from scipy.spatial import cKDTree
from scipy.spatial.transform import Rotation

spec = importlib.util.spec_from_file_location("clouds", pathlib.Path(__file__).with_name("register-clouds.py"))
clouds = importlib.util.module_from_spec(spec)
spec.loader.exec_module(clouds)


def phone_up(path):
    lines = [line for line in path.read_text().splitlines() if line and not line.startswith("#")]
    ups, centers = [], []
    for line in lines[::2]:
        fields = line.split()
        q = np.asarray(fields[1:5], float)
        rotation = Rotation.from_quat(q[[1, 2, 3, 0]]).as_matrix()
        ups.append(rotation.T @ [0., -1., 0.])
        centers.append(-rotation.T @ np.asarray(fields[5:8], float))
    up = np.median(ups, axis=0)
    up /= np.linalg.norm(up)
    deviations = np.degrees(np.arccos(np.clip(np.asarray(ups) @ up, -1., 1.)))
    return up, np.asarray(centers), {"images": len(ups), "up_prior": up.tolist(),
                                    "up_deviation_median_deg": float(np.median(deviations)),
                                    "up_deviation_p90_deg": float(np.quantile(deviations, .9)),
                                    "measured_gravity": False}


def floor_candidates(points, up, cameras, rng, tolerance, max_angle):
    sample = clouds.sample(points, 3500, rng)
    threshold = np.cos(np.radians(max_angle))
    candidates = []
    # Fitting a low plane, not assuming that an image-axis estimate is vertical.
    for _ in range(2500):
        p = sample[rng.choice(len(sample), 3, replace=False)]
        normal = np.cross(p[1] - p[0], p[2] - p[0])
        norm = np.linalg.norm(normal)
        if norm < 1e-8:
            continue
        normal /= norm
        if normal @ up < 0:
            normal *= -1
        if normal @ up < threshold:
            continue
        offset = float(normal @ p[0])
        if np.mean(cameras @ normal > offset + tolerance) < .9:
            continue
        mask = np.abs(sample @ normal - offset) < tolerance
        if mask.sum() < 100:
            continue
        if any(abs(normal @ n) > .99 and abs(offset - d) < tolerance * 2 for _, n, d in candidates):
            continue
        candidates.append((int(mask.sum()), normal.copy(), offset))
        candidates.sort(key=lambda item: item[0], reverse=True)
        candidates = candidates[:12]
    if not candidates:
        raise ValueError("no supported low plane below camera centers")
    result = []
    for _, normal, offset in candidates:
        selected = points[np.abs(points @ normal - offset) < tolerance]
        _, _, vh = np.linalg.svd(selected - selected.mean(axis=0), full_matrices=False)
        refined = vh[-1]
        if refined @ up < 0:
            refined *= -1
        offset = float(np.median(selected @ refined))
        residual = np.abs(points @ refined - offset)
        mask = residual < tolerance
        if np.mean(cameras @ refined > offset + tolerance) < .9:
            continue
        below_fraction = float(np.mean(points @ refined < offset - tolerance * 2))
        # A tabletop has substantial scene geometry below it; a floor should not.
        if below_fraction > .08:
            continue
        result.append({"normal": refined, "offset": offset, "support": int(mask.sum()),
                       "below_fraction": below_fraction,
                       "median_residual_native": float(np.median(residual[mask])),
                       "prior_angle_deg": float(np.degrees(np.arccos(np.clip(refined @ up, -1, 1))))})
    result.sort(key=lambda item: item["support"], reverse=True)
    if not result:
        raise ValueError("all low-plane candidates have substantial geometry below them")
    return result


def level(points, plane):
    matrix = Rotation.align_vectors([[0., 0., 1.]], [plane["normal"]])[0].as_matrix()
    return points @ matrix.T - [0., 0., plane["offset"]], matrix


def fit_yaw(source, target):
    ca, cb = source[:, :2].mean(axis=0), target[:, :2].mean(axis=0)
    x, y = source[:, :2] - ca, target[:, :2] - cb
    u, _, vt = np.linalg.svd(y.T @ x)
    diagonal = np.ones(2); diagonal[-1] = np.linalg.det(u @ vt)
    rotation = np.eye(3); rotation[:2, :2] = (u * diagonal) @ vt
    numerator = np.sum(y * (x @ rotation[:2, :2].T)) + np.sum(source[:, 2] * target[:, 2])
    denominator = np.sum(x * x) + np.sum(source[:, 2] ** 2)
    scale = float(numerator / max(denominator, 1e-12))
    translation = np.r_[cb - scale * (rotation[:2, :2] @ ca), 0.]
    return scale, rotation, translation


def refine(source, target, candidate, iterations, bounds):
    tree = cKDTree(target)
    for _ in range(iterations):
        transformed = clouds.apply(source, candidate)
        da, ia = tree.query(transformed)
        db, ib = cKDTree(transformed).query(target)
        ka, kb = da <= np.quantile(da, .8), db <= np.quantile(db, .8)
        updated = fit_yaw(np.concatenate((source[ka], source[ib[kb]])),
                          np.concatenate((target[ia[ka]], target[kb])))
        if not bounds[0] <= updated[0] <= bounds[1]:
            break
        delta = np.sqrt(np.mean(np.sum((clouds.apply(source, updated) - transformed) ** 2, axis=1)))
        candidate = updated
        if delta < 1e-5:
            break
    return candidate


def plane_json(plane):
    return {k: v.tolist() if isinstance(v, np.ndarray) else v for k, v in plane.items()}


def self_test():
    rng = np.random.default_rng(9)
    source = rng.normal(size=(200, 3)); source[:, 2] = abs(source[:, 2])
    truth = (1.6, Rotation.from_euler("z", 37, degrees=True).as_matrix(), np.array([2., -1., 0.]))
    target = clouds.apply(source, truth)
    fitted = fit_yaw(source, target)
    assert np.allclose(clouds.apply(source, fitted), target, atol=1e-9)
    plane = {"normal": np.array([.2, 0., 1.]) / np.sqrt(1.04), "offset": -.5}
    points = np.column_stack((rng.normal(size=50), rng.normal(size=50), np.zeros(50)))
    points[:, 2] = (plane["offset"] - plane["normal"][0] * points[:, 0]) / plane["normal"][2]
    flattened, _ = level(points, plane)
    assert np.max(np.abs(flattened[:, 2])) < 1e-9
    print(json.dumps({"self_test": "passed", "constrained_similarity": True, "floor_leveling": True,
                      "note": "Algebra checks, not real-scene registration qualification."}))


def run(source, target, image_path, tolerance=.15, seed=74):
    started = time.monotonic()
    rng = np.random.default_rng(seed)
    a_train, a_test, a_split = clouds.spatial_split(source, seed)
    b_train, b_test, b_split = clouds.spatial_split(target, seed + 1)
    up, cameras, up_report = phone_up(image_path)
    source_tolerance = float(np.linalg.norm(np.quantile(a_train, .98, axis=0) - np.quantile(a_train, .02, axis=0)) * .004)
    pa = floor_candidates(a_train, up, cameras, rng, source_tolerance, 45.)
    pb = floor_candidates(b_train, np.array([0., 0., 1.]), np.zeros((1, 3)), rng, .04, 15.)
    aa, ra = level(a_train, pa[0]); bb, rb = level(b_train, pb[0])
    a = clouds.sample(aa, 700, rng); b = clouds.sample(bb, 700, rng)
    base = float(np.linalg.norm(np.std(b[:, :2], axis=0)) / np.linalg.norm(np.std(a[:, :2], axis=0)))
    ca, cb = np.median(a, axis=0), np.median(b, axis=0)
    candidates = []
    for angle in np.arange(0., 360., 5.):
        rotation = Rotation.from_euler("z", angle, degrees=True).as_matrix()
        for factor in np.exp(np.linspace(-1.6, 1.6, 11)):
            scale = base * factor
            translation = cb - scale * (rotation @ ca); translation[2] = 0.
            candidate = refine(a, b, (scale, rotation, translation), 18, (base * .1, base * 10))
            candidates.append((clouds.training_score(a, b, candidate), candidate))
    candidates.sort(key=lambda item: item[0])
    unique = []
    for score, candidate in candidates:
        if all(clouds.distinct(candidate, old, a) for _, old in unique):
            unique.append((score, candidate))
        if len(unique) >= 16:
            break
    aa_fit = clouds.sample(aa, 6000, rng); bb_fit = clouds.sample(bb, 6000, rng)
    refined = []
    for _, candidate in unique:
        candidate = refine(aa_fit, bb_fit, candidate, 65, (base * .1, base * 10))
        refined.append((clouds.training_score(aa_fit, bb_fit, candidate), candidate))
    refined.sort(key=lambda item: item[0])
    score, local = refined[0]
    scale, rotation, translation = local
    absolute = (scale, rb.T @ rotation @ ra,
                rb.T @ (translation + [0, 0, pb[0]["offset"]] - scale * (rotation @ [0, 0, pa[0]["offset"]])))
    da = cKDTree(b_train).query(clouds.apply(a_test, absolute))[0]
    db = cKDTree(clouds.apply(a_train, absolute)).query(b_test)[0]
    forward, reverse = clouds.summary(da, tolerance), clouds.summary(db, tolerance)
    competing = [c for s, c in refined[1:] if clouds.distinct(local, c, aa_fit) and s <= score * 1.10 + .01]
    reasons = []
    if forward["within_tolerance_fraction"] < .60:
        reasons.append("insufficient_heldout_sfm_to_hesai_coverage")
    if reverse["within_tolerance_fraction"] < .40:
        reasons.append("insufficient_heldout_hesai_to_sfm_coverage")
    if max(forward["median_m"], reverse["median_m"]) > tolerance:
        reasons.append("heldout_median_exceeds_tolerance")
    if competing:
        reasons.append("competing_training_fits")
    if len(pa) > 1 and pa[1]["support"] > pa[0]["support"] * .8 and abs(pa[1]["offset"] - pa[0]["offset"]) > source_tolerance * 2:
        reasons.append("ambiguous_source_floor_plane")
    return {"schema": "wendy.floor-constrained-registration.v1", "camera_up": up_report,
            "source_floor_candidates": [plane_json(p) for p in pa],
            "target_floor_candidates": [plane_json(p) for p in pb],
            "source_split": a_split, "target_split": b_split,
            "candidate": clouds.serialize(absolute), "candidates_tested": len(candidates),
            "training_score_m": score, "competing_fits": len(competing),
            "heldout": {"sfm_to_hesai_train": forward, "hesai_to_sfm_train": reverse},
            "gates": {"geometry_gates_passed": not reasons, "rejection_reasons": reasons,
                      "distance_tolerance_m": tolerance},
            "elapsed_s": time.monotonic() - started,
            "metric_scale_known": False, "qualified_for_navigation": False,
            "calibration_activated": False, "robot_calls": 0,
            "limitations": ["Image-up is not measured gravity; floor candidates are inferred.",
                            "Yaw/scale multistart is not globally exhaustive.",
                            "Geometry agreement does not establish camera-B feature correspondence.",
                            "Any candidate requires independent metric and image validation before activation."]}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("source", nargs="?", type=pathlib.Path)
    parser.add_argument("target", nargs="?", type=pathlib.Path)
    parser.add_argument("images", nargs="?", type=pathlib.Path)
    parser.add_argument("output", nargs="?", type=pathlib.Path)
    parser.add_argument("--self-test", action="store_true")
    args = parser.parse_args()
    if args.self_test:
        self_test(); return
    if not all((args.source, args.target, args.images, args.output)):
        parser.error("source, target, images and output are required")
    if args.output.exists():
        parser.error("refusing to overwrite prior experiment evidence")
    source, _ = clouds.load_cloud(args.source); target, _ = clouds.load_cloud(args.target)
    try:
        result = run(source, target, args.images)
    except ValueError as error:
        result = {"schema": "wendy.floor-constrained-registration.v1", "error": str(error),
                  "qualified_for_navigation": False, "calibration_activated": False,
                  "gates": {"geometry_gates_passed": False}, "robot_calls": 0}
    result["inputs"] = {name: {"path": str(path), "sha256": clouds.fingerprint(path)}
                        for name, path in (("source", args.source), ("target", args.target), ("images", args.images))}
    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_text(json.dumps(result, indent=2, allow_nan=False) + "\n")
    print(json.dumps({k: result[k] for k in ("gates", "heldout", "candidate", "elapsed_s", "competing_fits", "error") if k in result}))
    if not result["gates"]["geometry_gates_passed"]:
        raise SystemExit(2)


if __name__ == "__main__":
    main()
