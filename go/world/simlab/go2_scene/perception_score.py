"""Score a completed box-finding trial against the test room's visible instance masks."""
import argparse
import hashlib
import json
from collections import Counter, defaultdict
from pathlib import Path

import numpy as np
from PIL import Image


def match_instances(observations, masks, truth, targets, min_pixels, min_iou):
    """Match visible targets to predicted masks one-to-one, highest IoU first."""
    visible = {i: truth == i for i in targets if np.count_nonzero(truth == i) >= min_pixels}
    candidates = []
    for j, mask in enumerate(masks):
        if mask is None:
            continue
        if mask.shape != truth.shape:
            raise ValueError("mask and truth image sizes differ")
        for i, silhouette in visible.items():
            iou = np.count_nonzero(mask & silhouette) / np.count_nonzero(mask | silhouette)
            if iou >= min_iou:
                candidates.append((iou, i, j))
    matches, assigned = {}, set()
    for iou, i, j in sorted(candidates, key=lambda x: (-x[0], x[1], x[2])):
        if i not in matches and j not in assigned:
            matches[i] = (iou, observations[j])
            assigned.add(j)
    return visible.keys(), matches


def score_trial(trial_dir, min_pixels=64, min_iou=0.5):
    trial_dir = Path(trial_dir)
    report = json.loads((trial_dir / "observations.json").read_text())
    capture = trial_dir / report["capture"]
    manifest = (capture / "frames.json").read_bytes()
    if hashlib.sha256(manifest).hexdigest() != report["capture_sha256"]:
        raise ValueError("trial and capture manifests differ")
    frames = json.loads(manifest)["frames"]
    if [f["id"] for f in frames] != [f["id"] for f in report["frames"]]:
        raise ValueError("trial and capture frame IDs differ")
    if min_pixels < 1 or not 0 < min_iou <= 1:
        raise ValueError("invalid visibility or IoU threshold")
    targets = {o["id"]: o for o in json.loads((capture / "truth/objects.json").read_text())["objects"]}
    scenario_path = capture / "truth/scenario.json"
    scenario = json.loads(scenario_path.read_text()) if scenario_path.is_file() else None
    if not targets:
        raise ValueError("capture has no annotated targets")

    cameras = defaultdict(Counter)
    observed_ids = defaultdict(set)
    truth_ids = defaultdict(set)
    identity_cameras = defaultdict(set)
    center_errors, surface_errors, ious, details = [], [], [], []
    for frame in report["frames"]:
        with Image.open(capture / "truth" / (frame["id"] + ".png")) as image:
            truth = np.array(image)
        obs = frame["observations"]
        masks = []
        for o in obs:
            if o.get("mask"):
                with Image.open(trial_dir / o["mask"]) as image:
                    masks.append(np.array(image, dtype=bool))
            else:
                masks.append(None)
        visible, matches = match_instances(obs, masks, truth, targets, min_pixels, min_iou)
        counts = cameras[frame["camera"]]
        counts.update(frames=1, visible=len(visible), predictions=len(obs), matched=len(matches))
        scene_frame = scenario["frames"][frame["id"]] if scenario else {}
        for i in visible:
            detail = {"frame": frame["id"], "target": targets[i]["name"], "matched": i in matches}
            if scene_frame:
                detail["phase"] = scene_frame["phase"]
            if i in matches:
                iou, detection = matches[i]
                detail.update(mask_iou=iou, object_id=detection["object_id"])
                ious.append(iou)
                if detection["position_m"] is not None:
                    counts["localized_matches"] += 1
                    target = targets[i]
                    center = scene_frame.get("centers_world_m", {}).get(target["name"], target["center_world_m"])
                    if scenario and target["name"] == scenario.get("relocated_target"):
                        center = scene_frame["centers_world_m"][target["name"]]
                    offset = np.subtract(detection["position_m"], center)
                    error = float(np.linalg.norm(offset))
                    detail["position_m"] = detection["position_m"]
                    detail["surface_to_center_m"] = error
                    center_errors.append(error)
                    # These seven annotated solids are axis-aligned boxes. A valid
                    # visible-surface estimate normally lies on a face, off-centre.
                    delta = np.abs(offset) - target["half_extents_m"]
                    surface_error = abs(float(np.linalg.norm(np.maximum(delta, 0)) + min(max(delta), 0)))
                    surface_errors.append(surface_error)
                    detail["distance_to_surface_m"] = surface_error
                if detection["object_id"] is not None:
                    counts["associated_matches"] += 1
                    identity = detection["object_id"]
                    observed_ids[i].add(identity)
                    truth_ids[identity].add(i)
                    identity_cameras[identity].add(frame["camera"])
            details.append(detail)
    totals = sum(cameras.values(), Counter())
    return {
        "min_visible_pixels": min_pixels, "min_mask_iou": min_iou, "totals": dict(totals),
        "by_camera": {k: dict(v) for k, v in cameras.items()},
        "visible_target_recall": totals["matched"] / totals["visible"] if totals["visible"] else None,
        "mask_precision": totals["matched"] / totals["predictions"] if totals["predictions"] else None,
        "targets_linked_across_cameras": sorted({targets[next(iter(truth_ids[oid]))]["name"]
                                                for oid, cams in identity_cameras.items()
                                                if len(cams) > 1 and len(truth_ids[oid]) == 1}),
        "mapped_ids_without_a_target_match": [obj["object_id"] for obj in report["objects"]
                                               if obj["object_id"] not in truth_ids],
        "matched_mean_iou": float(np.mean(ious)) if ious else None,
        "matched_p95_surface_to_center_m": float(np.percentile(center_errors, 95)) if center_errors else None,
        "matched_p95_distance_to_surface_m": float(np.percentile(surface_errors, 95)) if surface_errors else None,
        "targets_with_multiple_object_ids": [targets[i]["name"] for i, ids in observed_ids.items() if len(ids) > 1],
        "object_ids_shared_by_targets": [i for i, ids in truth_ids.items() if len(ids) > 1],
        "sightings": details,
    }


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--trial", required=True, type=Path)
    p.add_argument("--min-visible-pixels", type=int, default=64)
    p.add_argument("--min-iou", type=float, default=0.5)
    args = p.parse_args()
    print(json.dumps(score_trial(args.trial, args.min_visible_pixels, args.min_iou), indent=2))


if __name__ == "__main__":
    main()
