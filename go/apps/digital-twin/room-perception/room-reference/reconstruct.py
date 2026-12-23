#!/usr/bin/env python3
"""Offline CPU SfM. Writes unscaled geometry; never activates robot calibration."""
import argparse
import hashlib
import json
import pathlib
import tarfile
import time

import numpy as np
import pycolmap as colmap


def export_models(models, output, manifest):
    summaries = [{"id": index, "registered_images": model.num_reg_images(),
                  "points3D": model.num_points3D(), "mean_reprojection_error_px": model.compute_mean_reprojection_error()}
                 for index, model in models.items()]
    result = {"schema": 1, "input_frames": len(manifest["frames"]), "source_sha256": manifest["source_sha256"],
              "models": summaries, "metric_scale_known": False, "calibration_activated": False}
    if models:
        best_id = max(models, key=lambda k: models[k].num_reg_images())
        best = models[best_id]
        best.export_PLY(output / "sparse.ply")
        np.savez_compressed(output / "points.npz",
                            xyz=np.array([p.xyz for p in best.points3D.values()]),
                            rgb=np.array([p.color for p in best.points3D.values()]))
        (output / "best-text").mkdir(exist_ok=True)
        best.write_text(output / "best-text")
        result["best_model"] = best_id
    (output / "reconstruction.json").write_text(json.dumps(result, indent=2) + "\n")
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("archive", type=pathlib.Path)
    parser.add_argument("sha256")
    parser.add_argument("output", type=pathlib.Path)
    parser.add_argument("--threads", type=int, default=8)
    args = parser.parse_args()
    args.output.mkdir(parents=True, exist_ok=True)
    with args.archive.open("rb") as source:
        if hashlib.file_digest(source, "sha256").hexdigest() != args.sha256:
            raise ValueError("archive checksum mismatch")
    with tarfile.open(args.archive) as archive:
        archive.extractall(args.output / "input", filter="data")
    images = args.output / "input/images"
    manifest = json.loads((args.output / "input/manifest.json").read_text())
    for frame in manifest["frames"]:
        path = images / frame["name"]
        if path.parent != images or hashlib.sha256(path.read_bytes()).hexdigest() != frame["sha256"]:
            raise ValueError("frame checksum/path mismatch")
    start = time.monotonic()
    def progress(stage, **fields):
        with (args.output / "progress.jsonl").open("a") as log:
            log.write(json.dumps({"stage": stage, "elapsed_s": time.monotonic() - start, **fields}) + "\n")
    database = args.output / "database.db"
    extraction = colmap.FeatureExtractionOptions()
    extraction.num_threads = args.threads
    extraction.sift.max_num_features = 8192
    reader = colmap.ImageReaderOptions()
    reader.camera_model = "SIMPLE_RADIAL"
    progress("features")
    colmap.extract_features(database, images, camera_mode=colmap.CameraMode.SINGLE,
                            reader_options=reader, extraction_options=extraction, device=colmap.Device.cpu)
    matching = colmap.FeatureMatchingOptions()
    matching.num_threads = args.threads
    pairing = colmap.SequentialPairingOptions()
    pairing.overlap = 12
    progress("matching")
    colmap.match_sequential(database, matching_options=matching, pairing_options=pairing, device=colmap.Device.cpu)
    options = colmap.IncrementalPipelineOptions()
    options.num_threads = args.threads
    options.random_seed = 0
    options.ba_use_gpu = False
    options.max_num_models = 5
    options.max_runtime_seconds = 900
    progress("mapping")
    models = colmap.incremental_mapping(database, images, args.output / "sparse", options=options)
    result = export_models(models, args.output, manifest)
    progress("complete", **result)
    if not models:
        raise RuntimeError("no reconstructable model; see reconstruction.json")


if __name__ == "__main__":
    main()
