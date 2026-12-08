#!/usr/bin/env python3
"""Offline, scale-aware cloud registration experiment. Never activates calibration.

This deliberately conservative geometry-only baseline is not a global-registration
guarantee. It proposes Sim(3) candidates using PCA multistart and trimmed ICP,
then reports unseen spatial-block errors, competing fits and degeneracy.
"""
import argparse
import hashlib
import itertools
import json
import math
import pathlib
import time

import numpy as np
from scipy.spatial import cKDTree
from scipy.spatial.transform import Rotation


def fingerprint(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()


def load_cloud(path):
    with np.load(path, allow_pickle=False) as data:
        key = next((k for k in ("xyz", "xyzi", "points") if k in data), None)
        if key is None:
            raise ValueError(f"{path}: expected xyz, xyzi or points")
        raw = np.asarray(data[key], dtype=float)
    if raw.ndim != 2 or raw.shape[1] < 3:
        raise ValueError("cloud must be N x >=3")
    xyz = raw[:, :3]
    xyz = xyz[np.isfinite(xyz).all(axis=1)]
    low, high = np.quantile(xyz, [.005, .995], axis=0)
    keep = ((xyz >= low) & (xyz <= high)).all(axis=1)
    return xyz[keep], {"raw_points": len(raw), "finite_points": len(xyz),
                       "retained_points": int(keep.sum()), "tail_trim_per_axis": .005}


def spatial_split(points, seed=73):
    """Whole 3D blocks, rather than neighboring point rows, are held out."""
    low, high = np.quantile(points, [.02, .98], axis=0)
    edge = float(np.linalg.norm(high - low) / 18)
    if edge <= 0:
        raise ValueError("zero-size cloud")
    cells = np.floor((points - low) / edge).astype(np.int64)
    hashed = ((cells[:, 0] * 73856093) ^ (cells[:, 1] * 19349663)
              ^ (cells[:, 2] * 83492791) ^ seed)
    holdout = (hashed % 5) == 0
    if min(holdout.sum(), (~holdout).sum()) < 50:
        raise ValueError("insufficient independent spatial holdout")
    return points[~holdout], points[holdout], {
        "block_edge_native_units": edge, "train_points": int((~holdout).sum()),
        "heldout_points": int(holdout.sum()), "heldout_blocks": len(np.unique(cells[holdout], axis=0)),
        "split_seed": seed, "method": "3D block hash; all points in each held-out block excluded from fitting",
    }


def sample(points, limit, rng):
    return points if len(points) <= limit else points[rng.choice(len(points), limit, replace=False)]


def apply(points, candidate):
    return candidate[0] * (points @ candidate[1].T) + candidate[2]


def umeyama(source, target):
    a, b = source.mean(axis=0), target.mean(axis=0)
    x, y = source - a, target - b
    u, singular, vt = np.linalg.svd(y.T @ x / len(x))
    signs = np.ones(3)
    signs[-1] = np.linalg.det(u @ vt)
    rotation = (u * signs) @ vt
    variance = np.mean(np.sum(x * x, axis=1))
    if variance < 1e-12:
        raise ValueError("degenerate source variance")
    scale = float(np.dot(singular, signs) / variance)
    return scale, rotation, b - scale * (rotation @ a)


def pca(points):
    center = np.median(points, axis=0)
    values, vectors = np.linalg.eigh(np.cov((points - center).T))
    order = np.argsort(values)[::-1]
    vectors = vectors[:, order]
    if np.linalg.det(vectors) < 0:
        vectors[:, -1] *= -1
    return center, values[order], vectors


def seeds(source, target):
    ca, va, aa = pca(source)
    cb, vb, ab = pca(target)
    base_scale = float(np.sqrt(vb.sum() / va.sum()))
    for permutation in itertools.permutations(range(3)):
        for signs in itertools.product((-1, 1), repeat=3):
            axis = np.eye(3)[:, permutation] * np.array(signs)
            rotation = ab @ axis @ aa.T
            if np.linalg.det(rotation) < .99:
                continue
            for multiplier in (.25, .4, .63, 1., 1.59, 2.52, 4.):
                scale = base_scale * multiplier
                yield (scale, rotation, cb - scale * (rotation @ ca)), base_scale


def refine(source, target, candidate, iterations, scale_bounds):
    tree = cKDTree(target)
    for _ in range(iterations):
        transformed = apply(source, candidate)
        distances, indices = tree.query(transformed, workers=1)
        reverse_distances, reverse_indices = cKDTree(transformed).query(target, workers=1)
        # The trim ratio is fixed before seeing validation data. No held-out
        # source/target point participates in correspondences or optimization.
        keep = distances <= np.quantile(distances, .70)
        reverse_keep = reverse_distances <= np.quantile(reverse_distances, .70)
        if keep.sum() < 30:
            break
        # Fit both directions: a one-way trimmed fit can shrink a point cloud
        # into a dense target patch, producing a spurious scale estimate.
        proposed = umeyama(np.concatenate((source[keep], source[reverse_indices[reverse_keep]])),
                           np.concatenate((target[indices[keep]], target[reverse_keep])))
        if not scale_bounds[0] <= proposed[0] <= scale_bounds[1]:
            break
        delta = np.sqrt(np.mean(np.sum((apply(source, proposed) - transformed) ** 2, axis=1)))
        candidate = proposed
        if delta < 1e-5:
            break
    return candidate


def distances(source, target, candidate):
    transformed = apply(source, candidate)
    return cKDTree(target).query(transformed, workers=1)[0], cKDTree(transformed).query(target, workers=1)[0]


def summary(values, tolerance):
    return {"count": len(values), "median_m": float(np.median(values)),
            "p90_m": float(np.quantile(values, .90)),
            "within_tolerance_fraction": float(np.mean(values <= tolerance))}


def training_score(source, target, candidate):
    forward, reverse = distances(source, target, candidate)
    # Symmetric scoring resists shrinking a cloud into one small patch. Both
    # medians and upper tails count; this is not a proof of correct registration.
    return float(sum(np.quantile(d, .5) + .5 * np.quantile(d, .8) for d in (forward, reverse)))


def distinct(a, b, source):
    displacement = np.linalg.norm(apply(source, a) - apply(source, b), axis=1)
    angle = float(np.degrees(Rotation.from_matrix(a[1] @ b[1].T).magnitude()))
    return np.median(displacement) > .25 or angle > 10 or abs(math.log(a[0] / b[0])) > .08


def serialize(candidate):
    scale, rotation, translation = candidate
    matrix = np.eye(4)
    matrix[:3, :3] = scale * rotation
    matrix[:3, 3] = translation
    return {"scale_m_per_sfm_unit": float(scale), "rotation_hesai_from_sfm": rotation.tolist(),
            "translation_hesai_m": translation.tolist(), "similarity_matrix": matrix.tolist(),
            "convention": "X_hesai = scale * rotation_hesai_from_sfm @ X_sfm + translation_hesai_m"}


def register(source, target, tolerance=.15, seed=73, coarse_limit=1200, iterations=35):
    started = time.monotonic()
    source_train, source_test, source_split = spatial_split(source, seed)
    target_train, target_test, target_split = spatial_split(target, seed + 1)
    rng = np.random.default_rng(seed)
    a = sample(source_train, coarse_limit, rng)
    b = sample(target_train, coarse_limit, rng)
    candidates = []
    for candidate, base_scale in seeds(a, b):
        candidate = refine(a, b, candidate, iterations, (base_scale * .1, base_scale * 10))
        candidates.append((training_score(a, b, candidate), candidate))
    candidates.sort(key=lambda item: item[0])
    unique = []
    for score, candidate in candidates:
        if all(distinct(candidate, old, a) for _, old in unique):
            unique.append((score, candidate))
        if len(unique) >= 16:
            break
    aa = sample(source_train, 6000, rng)
    bb = sample(target_train, 6000, rng)
    refined = []
    for _, candidate in unique:
        updated = refine(aa, bb, candidate, 60, (base_scale * .1, base_scale * 10))
        refined.append((training_score(aa, bb, updated), updated))
    refined.sort(key=lambda item: item[0])
    best_score, best = refined[0]
    # Holdout is consulted only after selecting the best fit on training data.
    transformed_test = apply(source_test, best)
    forward = cKDTree(target_train).query(transformed_test, workers=1)[0]
    reverse = cKDTree(apply(source_train, best)).query(target_test, workers=1)[0]
    forward_summary, reverse_summary = summary(forward, tolerance), summary(reverse, tolerance)
    support = transformed_test[forward <= tolerance]
    eigenvalues = np.linalg.eigvalsh(np.cov(support.T)) if len(support) >= 4 else np.zeros(3)
    dimensionality = float(eigenvalues[0] / max(eigenvalues[-1], 1e-12))
    competing = [(score, candidate) for score, candidate in refined[1:]
                 if distinct(best, candidate, aa) and score <= best_score * 1.10 + .01]
    reasons = []
    if forward_summary["within_tolerance_fraction"] < .60:
        reasons.append("insufficient_heldout_sfm_to_hesai_coverage")
    if reverse_summary["within_tolerance_fraction"] < .40:
        reasons.append("insufficient_heldout_hesai_to_sfm_coverage")
    if max(forward_summary["median_m"], reverse_summary["median_m"]) > tolerance:
        reasons.append("heldout_median_exceeds_tolerance")
    if dimensionality < .005:
        reasons.append("matched_geometry_near_planar_or_degenerate")
    if len(support) < 100:
        reasons.append("insufficient_heldout_3d_support")
    if competing:
        reasons.append("competing_training_fits_with_materially_different_transform")
    return {"schema": "wendy.offline-cloud-registration.v1", "candidate": serialize(best),
            "training_score_m": best_score, "candidates_tested": len(candidates),
            "refined_distinct_candidates": len(refined),
            "source_split": source_split, "target_split": target_split,
            "heldout": {"sfm_to_hesai_train": forward_summary, "hesai_to_sfm_train": reverse_summary,
                        "matched_support_points": len(support), "matched_covariance_min_max_ratio": dimensionality},
            "gates": {"geometry_gates_passed": not reasons, "rejection_reasons": reasons,
                      "distance_tolerance_m": tolerance, "source_min_coverage": .60,
                      "target_min_coverage": .40, "min_covariance_ratio": .005,
                      "ambiguity_score_ratio": 1.10, "ambiguity_score_slack_m": .01},
            "alternatives": [{"training_score_m": score, "transform": serialize(candidate),
                              "competes_with_best": any(candidate is other for _, other in competing)}
                             for score, candidate in refined[1:]],
            "metric_scale_known": False, "calibration_activated": False,
            "qualified_for_navigation": False, "robot_calls": 0,
            "limitations": ["PCA plus local ICP is not globally exhaustive; absence of a competing seed is not uniqueness proof.",
                            "No image identities or physical correspondences establish this registration.",
                            "Spatial holdout measures geometry generalization, not independent sensor calibration accuracy.",
                            "Sparse/dense sampling, partial overlap and repeated room geometry can defeat this baseline.",
                            "A passing geometry candidate still requires independent scene/landmark and camera-pose verification."],
            "elapsed_s": time.monotonic() - started}


def self_test():
    rng = np.random.default_rng(12)
    # Distinct local structures with unknown rotation, scale and translation.
    # Broad smooth blobs do not uniquely encode their underlying point matches.
    centers = rng.uniform([-2, -1, -.6], [3, 1.5, 1.2], (30, 3))
    source = np.concatenate([rng.normal(center, .04, size=(180, 3)) for center in centers])
    truth = (1.7, Rotation.from_euler("xyz", [23, -17, 52], degrees=True).as_matrix(), np.array([2., -1., .4]))
    target = apply(source, truth) + rng.normal(0, .004, source.shape)
    result = register(source, target, .20, coarse_limit=700, iterations=30)
    fitted = result["candidate"]
    assert abs(fitted["scale_m_per_sfm_unit"] - 1.7) < .04, fitted
    assert np.linalg.norm(np.array(fitted["translation_hesai_m"]) - truth[2]) < .08, fitted
    assert result["gates"]["geometry_gates_passed"], result["gates"]
    assert not result["qualified_for_navigation"] and not result["calibration_activated"]
    planar = source.copy(); planar[:, 2] = 0
    rejected = register(planar, apply(planar, truth), .20, coarse_limit=500, iterations=20)
    assert "matched_geometry_near_planar_or_degenerate" in rejected["gates"]["rejection_reasons"]
    competing = (truth[0], Rotation.from_euler("z", 180, degrees=True).as_matrix() @ truth[1], truth[2])
    assert distinct(truth, competing, source)
    assert not distinct(truth, truth, source)
    print(json.dumps({"self_test": "passed", "positive_scale": fitted["scale_m_per_sfm_unit"],
                      "positive_geometry_gates": result["gates"], "planar_rejected": True,
                      "distinct_transform_check": "passed", "activation": False}))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("source", nargs="?", type=pathlib.Path, help="SfM points.npz (arbitrary units)")
    parser.add_argument("target", nargs="?", type=pathlib.Path, help="Hesai map.npz (metres)")
    parser.add_argument("output", nargs="?", type=pathlib.Path)
    parser.add_argument("--target-metadata", type=pathlib.Path)
    parser.add_argument("--tolerance-m", type=float, default=.15)
    parser.add_argument("--seed", type=int, default=73)
    parser.add_argument("--self-test", action="store_true")
    args = parser.parse_args()
    if args.self_test:
        self_test(); return
    if not all((args.source, args.target, args.output)):
        parser.error("source, target and output are required")
    if not 0 < args.tolerance_m <= .30:
        parser.error("tolerance must be in (0, .30] metres")
    source, source_info = load_cloud(args.source)
    target, target_info = load_cloud(args.target)
    result = register(source, target, args.tolerance_m, args.seed)
    result["inputs"] = {"source": {"path": str(args.source), "sha256": fingerprint(args.source), **source_info},
                        "target": {"path": str(args.target), "sha256": fingerprint(args.target), **target_info}}
    if args.target_metadata:
        metadata = json.loads(args.target_metadata.read_text())
        result["inputs"]["target"]["map_epoch"] = metadata.get("map_epoch")
        result["inputs"]["target"]["metadata_sha256"] = fingerprint(args.target_metadata)
    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_text(json.dumps(result, indent=2, allow_nan=False) + "\n")
    print(json.dumps({"output": str(args.output), "gates": result["gates"],
                      "heldout": result["heldout"], "candidate": result["candidate"],
                      "elapsed_s": result["elapsed_s"], "qualified_for_navigation": False}))
    if not result["gates"]["geometry_gates_passed"]:
        raise SystemExit(2)


if __name__ == "__main__":
    main()
