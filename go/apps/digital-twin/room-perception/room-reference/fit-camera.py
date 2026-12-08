#!/usr/bin/env python3
"""Fit an unscaled camera candidate and test unused 3D landmarks. No activation."""
import argparse
import json
from pathlib import Path

import cv2
import numpy as np


def fit(rows, width, height, bounded=False):
    # Repeated references to one 3D point are not independent landmarks.
    unique = {}
    for row in rows:
        key = row["point3D_id"]
        if key not in unique or row["reference_views"] > unique[key]["reference_views"]:
            unique[key] = row
    rows = sorted(unique.values(), key=lambda x: x["point3D_id"])
    report = {"landmarks": len(rows), "calibration_activated": False, "metric_scale_known": False,
              "qualified_for_navigation": False}
    if len(rows) < 24:
        return {**report, "accepted_visual_candidate": False, "reason": "insufficient_independent_landmarks"}
    xyz = np.array([r["xyz_unscaled"] for r in rows], np.float64)
    uv = np.array([r["pixel"] for r in rows], np.float64)
    # Stable split decided before fitting; independent 3D IDs never cross folds.
    check = np.zeros(len(rows), dtype=bool)
    check[np.random.default_rng(73).permutation(len(rows))[:max(6, len(rows) // 4)]] = True
    if min(check.sum(), (~check).sum()) < 6:
        return {**report, "accepted_visual_candidate": False, "reason": "insufficient_holdout_landmarks"}
    best = None
    cv2.setRNGSeed(73)
    for focal in np.geomspace(width * .35, width * 3, 24):
        k = np.array([[focal, 0, width / 2], [0, focal, height / 2], [0, 0, 1.]])
        ok, rotation, translation, inliers = cv2.solvePnPRansac(
            xyz[~check], uv[~check], k, np.zeros(5), iterationsCount=3000,
            reprojectionError=4, confidence=.999, flags=cv2.SOLVEPNP_EPNP)
        if not ok or inliers is None or len(inliers) < 16:
            continue
        ids = inliers.ravel()
        projection = cv2.projectPoints(xyz[~check][ids], rotation, translation, k, None)[0].reshape(-1, 2)
        error = np.linalg.norm(projection - uv[~check][ids], axis=1)
        score = (len(ids), -float(np.median(error)))
        if best is None or score > best[0]:
            best = (score, k, rotation, translation, ids)
    if best is None:
        return {**report, "accepted_visual_candidate": False, "reason": "no_pose_with_16_training_inliers"}
    _, k, rotation, translation, ids = best
    train_xyz, train_uv = xyz[~check][ids], uv[~check][ids]
    flags = (cv2.CALIB_USE_INTRINSIC_GUESS | cv2.CALIB_FIX_PRINCIPAL_POINT |
             cv2.CALIB_FIX_ASPECT_RATIO | cv2.CALIB_ZERO_TANGENT_DIST |
             cv2.CALIB_FIX_K2 | cv2.CALIB_FIX_K3)
    if bounded:
        from scipy.optimize import least_squares
        def residual(parameters):
            focal = np.exp(parameters[6])
            matrix = np.array([[focal, 0, width / 2], [0, focal, height / 2], [0, 0, 1.]])
            dist = np.array([parameters[7], 0., 0., 0., 0.])
            projected = cv2.projectPoints(train_xyz, parameters[:3], parameters[3:6], matrix, dist)[0].reshape(-1, 2)
            return (projected - train_uv).ravel()
        initial = np.r_[rotation.ravel(), translation.ravel(), np.log(k[0, 0]), 0.]
        lower = np.r_[np.full(6, -np.inf), np.log(width * .3), -1.]
        upper = np.r_[np.full(6, np.inf), np.log(width * 4), 1.]
        solved = least_squares(residual, initial, bounds=(lower, upper), loss="soft_l1", f_scale=2., max_nfev=2000)
        rotation, translation = solved.x[:3], solved.x[3:6]
        k[0, 0] = k[1, 1] = np.exp(solved.x[6])
        distortion = np.array([solved.x[7], 0., 0., 0., 0.])
    else:
        _, k, distortion, rotations, translations = cv2.calibrateCamera(
            [train_xyz.astype(np.float32)], [train_uv.astype(np.float32)], (width, height), k,
            np.zeros(5), flags=flags)
        rotation, translation = rotations[0], translations[0]
    projected = cv2.projectPoints(xyz[check], rotation, translation, k, distortion)[0].reshape(-1, 2)
    error = np.linalg.norm(projected - uv[check], axis=1)
    coverage = np.ptp(train_uv, axis=0) / [width, height]
    singular = np.linalg.svd(train_xyz - train_xyz.mean(axis=0), compute_uv=False)
    camera_points = xyz @ cv2.Rodrigues(rotation)[0].T + translation.ravel()
    valid = (np.quantile(error, .9) <= 6 and np.median(error) <= 3 and min(coverage) >= .3
             and np.all(camera_points[:, 2] > 0)
             and singular[-1] / singular[0] >= .01 and width * .3 <= k[0, 0] <= width * 4)
    return {**report, "accepted_visual_candidate": bool(valid),
            "reason": "visual_candidate_only" if valid else "independent_validation_failed",
            "train_inliers": len(ids), "check_landmarks": int(check.sum()),
            "check_median_px": float(np.median(error)), "check_p90_px": float(np.quantile(error, .9)),
            "coverage_xy_fraction": coverage.tolist(), "nonplanarity_ratio": float(singular[-1] / singular[0]),
            "refinement": "bounded_focal_and_radial" if bounded else "opencv_calibrate_camera",
            "all_landmarks_in_front": bool(np.all(camera_points[:, 2] > 0)),
            "camera_matrix": k.tolist(), "distortion": distortion.ravel().tolist(),
            "rotation_vector": rotation.ravel().tolist(), "translation_unscaled": translation.ravel().tolist()}


if __name__ == "__main__":
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("matches", type=Path)
    p.add_argument("output", type=Path)
    p.add_argument("--width", type=int, default=640)
    p.add_argument("--height", type=int, default=480)
    p.add_argument("--bounded", action="store_true", help="Constrain focal to0.3–4x width and radial k1 to[-1,1]; validation thresholds unchanged")
    a = p.parse_args()
    source = json.loads(a.matches.read_text())
    result = fit(source["correspondences"], a.width, a.height, a.bounded)
    if source.get("independent_validation") is False:
        result["fit_reason"] = result["reason"]
        result["accepted_visual_candidate"] = False
        result["reason"] = "pose_guided_matches_require_external_validation"
    a.output.write_text(json.dumps(result, indent=2) + "\n")
    print(json.dumps(result, indent=2))
