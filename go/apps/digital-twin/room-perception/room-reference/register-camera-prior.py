#!/usr/bin/env python3
"""Offline Sim3 initialization from unqualified visual pose/operator pin; no activation."""
import argparse
import importlib.util
import json
import pathlib
import time

import numpy as np
from scipy.spatial import cKDTree
from scipy.spatial.transform import Rotation

spec = importlib.util.spec_from_file_location("gravity", pathlib.Path(__file__).with_name("register-gravity.py"))
gravity = importlib.util.module_from_spec(spec); spec.loader.exec_module(gravity)
clouds = gravity.clouds


def run(source, target, previous, visual_pose, pin):
    started = time.monotonic()
    rng = np.random.default_rng(74)
    a_train, a_test, a_split = clouds.spatial_split(source, 74)
    b_train, b_test, b_split = clouds.spatial_split(target, 75)
    pa = previous["source_floor_candidates"][0]
    pb = previous["target_floor_candidates"][0]
    aa, ra = gravity.level(a_train, pa); bb, rb = gravity.level(b_train, pb)
    camera_rotation = Rotation.from_rotvec(visual_pose["rotation_vector"]).as_matrix()
    camera_center = -camera_rotation.T @ np.asarray(visual_pose["translation_unscaled"])
    optical_axis = camera_rotation.T @ [0., 0., 1.]
    center_level = ra @ camera_center - [0., 0., pa["offset"]]
    axis_level = ra @ optical_axis
    if np.linalg.norm(axis_level[:2]) < .1:
        raise ValueError("optical axis too vertical to initialize yaw from map heading")
    desired_axis = rb @ [np.cos(np.radians(pin[2])), np.sin(np.radians(pin[2])), 0.]
    yaw = np.arctan2(desired_axis[1], desired_axis[0]) - np.arctan2(axis_level[1], axis_level[0])
    # Pin height is unknown. Its Z is never used to initialize or validate scale.
    pin_level = rb @ [pin[0], pin[1], 0.]
    a = clouds.sample(aa, 700, rng); b = clouds.sample(bb, 700, rng)
    base = float(np.linalg.norm(np.std(b[:, :2], axis=0)) / np.linalg.norm(np.std(a[:, :2], axis=0)))
    candidates = []
    for delta in np.radians(np.arange(-60., 61., 15.)):
        rotation = Rotation.from_euler("z", yaw + delta).as_matrix()
        for factor in np.exp(np.linspace(-1.6, 1.6, 11)):
            scale = base * factor
            for dx in (-1., 0., 1.):
                for dy in (-1., 0., 1.):
                    translation = pin_level - scale * (rotation @ center_level) + [dx, dy, 0.]
                    translation[2] = 0.
                    # No pin penalty or heading penalty enters the refinement.
                    # Geometry may move the candidate away from its initial pin.
                    candidate = gravity.refine(a, b, (scale, rotation, translation), 18,
                                               (base * .1, base * 10))
                    candidates.append((clouds.training_score(a, b, candidate), candidate))
    candidates.sort(key=lambda item: item[0])
    unique = []
    for score, candidate in candidates:
        if all(clouds.distinct(candidate, old, a) for _, old in unique):
            unique.append((score, candidate))
        if len(unique) >= 16:
            break
    af = clouds.sample(aa, 6000, rng); bf = clouds.sample(bb, 6000, rng)
    refined = []
    for _, candidate in unique:
        candidate = gravity.refine(af, bf, candidate, 65, (base * .1, base * 10))
        refined.append((clouds.training_score(af, bf, candidate), candidate))
    refined.sort(key=lambda item: item[0])
    score, local = refined[0]
    scale, rotation, translation = local
    absolute = (scale, rb.T @ rotation @ ra,
                rb.T @ (translation + [0, 0, pb["offset"]] - scale * (rotation @ [0, 0, pa["offset"]])))
    transformed_test = clouds.apply(a_test, absolute)
    da = cKDTree(b_train).query(transformed_test)[0]
    db = cKDTree(clouds.apply(a_train, absolute)).query(b_test)[0]
    forward, reverse = clouds.summary(da, .15), clouds.summary(db, .15)
    support = transformed_test[da <= .15]
    eigen = np.linalg.eigvalsh(np.cov(support.T)) if len(support) >= 4 else np.zeros(3)
    dimensionality = float(eigen[0] / max(eigen[-1], 1e-12))
    competing = [(s, c) for s, c in refined[1:]
                 if clouds.distinct(local, c, af) and s <= score * 1.10 + .01]
    reasons = []
    if forward["within_tolerance_fraction"] < .60:
        reasons.append("insufficient_heldout_sfm_to_hesai_coverage")
    if reverse["within_tolerance_fraction"] < .40:
        reasons.append("insufficient_heldout_hesai_to_sfm_coverage")
    if max(forward["median_m"], reverse["median_m"]) > .15:
        reasons.append("heldout_median_exceeds_tolerance")
    if competing:
        reasons.append("competing_training_fits")
    if len(support) < 100 or dimensionality < .005:
        reasons.append("insufficient_nondegenerate_heldout_support")
    camera_map = clouds.apply(camera_center[None, :], absolute)[0]
    axis_map = absolute[1] @ optical_axis
    camera_yaw = float(np.degrees(np.arctan2(axis_map[1], axis_map[0])) % 360)
    return {"schema": "wendy.camera-prior-registration.v1", "candidate": clouds.serialize(absolute),
            "initialization_only": {"operator_pin_xy_m": pin[:2], "operator_heading_deg": pin[2],
                                    "operator_height_m": None, "surveyed": False,
                                    "visual_pose_qualified": visual_pose.get("accepted_visual_candidate", False),
                                    "yaw_center_deg": float(np.degrees(yaw) % 360),
                                    "heading_window_deg": 60., "xy_offsets_m": [-1., 0., 1.],
                                    "penalty_used_in_objective": False},
            "camera_after_geometry_refinement": {"xyz_map_candidate_m": camera_map.tolist(),
                                                  "heading_deg": camera_yaw,
                                                  "distance_from_initial_pin_xy_m": float(np.linalg.norm(camera_map[:2] - pin[:2])),
                                                  "height_is_estimated_not_measured": True},
            "source_split": a_split, "target_split": b_split,
            "candidates_tested": len(candidates), "competing_fits": len(competing),
            "training_score_m": score,
            "heldout": {"sfm_to_hesai_train": forward, "hesai_to_sfm_train": reverse,
                        "nonplanarity_ratio": dimensionality},
            "gates": {"geometry_gates_passed": not reasons, "rejection_reasons": reasons,
                      "distance_tolerance_m": .15},
            "elapsed_s": time.monotonic() - started,
            "metric_scale_known": False, "qualified_for_navigation": False,
            "calibration_activated": False, "robot_calls": 0,
            "limitations": ["Operator pin/heading and visual pose are unqualified initialization priors.",
                            "Camera height was not measured or constrained.",
                            "A good fit near an initialization prior is not independent metric validation.",
                            "PCA/floor and local ICP assumptions can miss a globally correct solution."]}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("source", type=pathlib.Path)
    parser.add_argument("target", type=pathlib.Path)
    parser.add_argument("gravity_report", type=pathlib.Path)
    parser.add_argument("visual_pose", type=pathlib.Path)
    parser.add_argument("output", type=pathlib.Path)
    parser.add_argument("--pin-x", type=float, required=True)
    parser.add_argument("--pin-y", type=float, required=True)
    parser.add_argument("--pin-yaw", type=float, required=True)
    args = parser.parse_args()
    if args.output.exists():
        parser.error("refusing to overwrite prior evidence")
    source, _ = clouds.load_cloud(args.source); target, _ = clouds.load_cloud(args.target)
    previous = json.loads(args.gravity_report.read_text())
    for name, path in (("source", args.source), ("target", args.target)):
        if clouds.fingerprint(path) != previous["inputs"][name]["sha256"]:
            parser.error(f"{name} cloud changed since floor fit")
    result = run(source, target, previous, json.loads(args.visual_pose.read_text()),
                 [args.pin_x, args.pin_y, args.pin_yaw])
    result["inputs"] = {name: {"path": str(path), "sha256": clouds.fingerprint(path)} for name, path in
                        (("source", args.source), ("target", args.target), ("floor_fit", args.gravity_report),
                         ("visual_pose", args.visual_pose))}
    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_text(json.dumps(result, indent=2, allow_nan=False) + "\n")
    print(json.dumps({k: result[k] for k in ("gates", "heldout", "competing_fits", "camera_after_geometry_refinement", "elapsed_s")}))
    if not result["gates"]["geometry_gates_passed"]:
        raise SystemExit(2)


if __name__ == "__main__":
    main()
