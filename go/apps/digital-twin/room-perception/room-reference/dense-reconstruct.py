#!/usr/bin/env python3
"""Bounded native-host COLMAP MVS; preserves SfM, monitors GPU and Qwen.

Run probe first, then batch with the same output directory. This produces an
unscaled dense cloud only; it cannot activate camera calibration or robot motion.
"""
import argparse
from collections import defaultdict
import hashlib
import json
import os
import pathlib
import subprocess
import sys
import time
import urllib.request


def save(path, value):
    path.write_text(json.dumps(value, indent=2, default=str, allow_nan=False) + "\n")


def health():
    try:
        with urllib.request.urlopen("http://127.0.0.1:18090/health", timeout=2) as response:
            return response.status == 200
    except Exception:
        return False


def gpu():
    command = ["nvidia-smi", "--query-gpu=name,driver_version,compute_cap,memory.total,memory.used,memory.free", "--format=csv,noheader,nounits"]
    result = subprocess.run(command, capture_output=True, text=True, check=True, timeout=5)
    rows = [x.strip() for x in result.stdout.strip().split(",")]
    if len(rows) != 6:
        raise RuntimeError("expected exactly one GPU")
    return {"name": rows[0], "driver": rows[1], "compute_capability": rows[2],
            "total_mib": int(rows[3]), "used_mib": int(rows[4]), "free_mib": int(rows[5]),
            "qwen_health": health(), "captured_unix": time.time()}


def process_gpu_mib(pid):
    result = subprocess.run(["nvidia-smi", "--query-compute-apps=pid,used_memory", "--format=csv,noheader,nounits"],
                            capture_output=True, text=True, check=True, timeout=5)
    for line in result.stdout.splitlines():
        fields = [x.strip() for x in line.split(",")]
        if len(fields) == 2 and fields[0] == str(pid):
            return int(fields[1])
    return 0


def export_ply(output):
    """Read the actual fused PLY; never infer output from a successful call."""
    import numpy as np
    path = output / "dense.ply"
    scalar = {"float": "<f4", "float32": "<f4", "double": "<f8", "float64": "<f8",
              "uchar": "u1", "uint8": "u1", "char": "i1", "int": "<i4", "uint": "<u4"}
    with path.open("rb") as stream:
        if stream.readline().strip() != b"ply":
            raise ValueError("not a PLY file")
        fields, count, vertex = [], None, False
        for _ in range(100):
            line = stream.readline().decode("ascii").strip()
            if line.startswith("format ") and line != "format binary_little_endian 1.0":
                raise ValueError("expected binary little-endian PLY")
            if line.startswith("element "):
                _, element, size = line.split()
                vertex = element == "vertex"
                if vertex:
                    count = int(size)
                elif count is None and int(size) != 0:
                    raise ValueError("vertex must be the first nonempty element")
            if line.startswith("property ") and vertex:
                _, kind, name = line.split()
                if kind not in scalar:
                    raise ValueError("unsupported PLY vertex property")
                fields.append((name, scalar[kind]))
            if line == "end_header":
                break
        else:
            raise ValueError("missing PLY header terminator")
        if not count or count > 5_000_000:
            raise ValueError("invalid fused vertex count")
        dtype = np.dtype(fields)
        body = stream.read(dtype.itemsize * count)
        if len(body) != dtype.itemsize * count:
            raise ValueError("truncated PLY vertex body")
        vertices = np.frombuffer(body, dtype=dtype, count=count)
    xyz = np.column_stack([vertices[name] for name in ("x", "y", "z")]).astype(np.float32)
    rgb = np.column_stack([vertices[name] for name in ("red", "green", "blue")]).astype(np.uint8)
    if not np.isfinite(xyz).all():
        raise ValueError("nonfinite fused coordinates")
    target = output / "dense-points.npz"
    if target.exists():
        raise ValueError("refusing to overwrite dense point export")
    np.savez_compressed(target, xyz=xyz, rgb=rgb)
    save(output / "fusion.json", {"points": len(xyz), "metric_scale_known": False,
                                   "calibration_activated": False, "qualified_for_navigation": False,
                                   "ply_sha256": hashlib.sha256(path.read_bytes()).hexdigest(),
                                   "npz_sha256": hashlib.sha256(target.read_bytes()).hexdigest(),
                                   "npz_bytes": target.stat().st_size, "dtype_xyz": "float32", "dtype_rgb": "uint8"})


def supervised(args, stage, timeout):
    before = gpu()
    if not before["qwen_health"] or before["free_mib"] < 3072:
        raise RuntimeError("Qwen unhealthy or less than 3072MiB GPU headroom")
    log_path = args.output / f"{stage}.log"
    command = [sys.executable, str(pathlib.Path(__file__).resolve()), str(args.reference), str(args.output),
               "--worker", stage, "--image-size", str(args.image_size)]
    if args.probe_reference:
        command += ["--probe-reference", args.probe_reference]
    start = time.monotonic(); samples = []; reason = None
    with log_path.open("w") as log:
        process = subprocess.Popen(command, stdout=log, stderr=subprocess.STDOUT,
                                   env={**os.environ, "CUDA_VISIBLE_DEVICES": "0", "OMP_NUM_THREADS": "4"})
        next_health = 0.
        while process.poll() is None:
            try:
                used = process_gpu_mib(process.pid)
                samples.append({"elapsed_s": round(time.monotonic() - start, 3), "process_gpu_mib": used})
                if used >= 1800:
                    reason = "process_gpu_memory_watchdog_1800MiB"
                if time.monotonic() - start > timeout:
                    reason = "stage_wall_time_exceeded"
                if time.monotonic() >= next_health:
                    if not health():
                        reason = "qwen_health_failed"
                    next_health = time.monotonic() + 2
            except Exception as error:
                reason = f"monitor_failed:{type(error).__name__}"
            if reason:
                process.terminate()
                try:
                    process.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    process.kill(); process.wait()
                break
            time.sleep(.10)
    result = {"stage": stage, "returncode": process.returncode, "stop_reason": reason,
              "elapsed_s": time.monotonic() - start, "before": before, "after": gpu(),
              "peak_observed_process_gpu_mib": max((x["process_gpu_mib"] for x in samples), default=0),
              "samples": samples, "sampled_watchdog_limit_mib": 1800,
              "limitation": "Polling watchdog, not a hard CUDA allocation cap; 200MiB margin below 2GiB.",
              "log": str(log_path)}
    save(args.output / f"{stage}-monitor.json", result)
    if process.returncode != 0 or reason or not result["after"]["qwen_health"]:
        raise RuntimeError(f"{stage} failed; see monitor and log")
    return result


def worker(args):
    import numpy as np
    import pycolmap as colmap
    workspace = args.output / "dense"
    if args.worker == "prepare":
        summary = json.loads((args.reference / "reconstruction.json").read_text())
        sparse = args.reference / "sparse" / str(summary["best_model"])
        model = colmap.Reconstruction(sparse)
        if not colmap.has_cuda:
            raise RuntimeError("wheel is not CUDA enabled")
        options = colmap.UndistortCameraOptions()
        options.max_image_size = args.image_size
        colmap.undistort_images(workspace, sparse, args.reference / "input" / "images",
                               undistort_options=options, num_patch_match_src_images=3, num_threads=4)
        # Select one well-supported reference by real shared 3D tracks, not a
        # convenient filename. Neighbor views must have nonzero triangulation.
        centers = {i: image.cam_from_world().inverse().translation for i, image in model.images.items()}
        neighbors = {}
        for i, image in model.images.items():
            votes = defaultdict(list)
            for point in image.points2D:
                if point.has_point3D():
                    for element in model.points3D[point.point3D_id].track.elements:
                        if element.image_id != i and element.image_id in centers:
                            votes[element.image_id].append(point.point3D_id)
            choices = []
            for j, point_ids in votes.items():
                xyz = np.array([model.points3D[p].xyz for p in point_ids[::max(1, len(point_ids) // 256)]])
                first, second = xyz - centers[i], xyz - centers[j]
                cosine = np.sum(first * second, axis=1) / (np.linalg.norm(first, axis=1) * np.linalg.norm(second, axis=1))
                angle = float(np.median(np.degrees(np.arccos(np.clip(cosine, -1, 1)))))
                if not 3. <= angle <= 40.:
                    continue
                choices.append((j, len(point_ids), angle))
            choices.sort(key=lambda item: item[1] * min(item[2], 15.) ** .5, reverse=True)
            choices = choices[:3]
            if len(choices) >= 2:
                neighbors[i] = choices
        if not neighbors:
            raise RuntimeError("no covisible source pair")
        if args.probe_reference:
            matching = [i for i in neighbors if model.images[i].name == args.probe_reference]
            if not matching:
                raise RuntimeError("requested reference has no sufficiently separated source views")
            reference_id = matching[0]
        else:
            reference_id = max(neighbors, key=lambda i: sum(n for _, n, _ in neighbors[i]))
        records = []
        for i, choices in neighbors.items():
            records.append({"reference": model.images[i].name,
                            "sources": [model.images[j].name for j, _, _ in choices],
                            "shared_tracks": [n for _, n, _ in choices],
                            "median_triangulation_angles_deg": [a for _, _, a in choices]})
        probe = next(record for record in records if record["reference"] == model.images[reference_id].name)
        def config(items):
            return "".join(record["reference"] + "\n" + ", ".join(record["sources"]) + "\n" for record in items)
        (workspace / "stereo" / "probe.cfg").write_text(config([probe]))
        (workspace / "stereo" / "batch.cfg").write_text(config(records))
        save(args.output / "prepared.json", {"probe": probe, "references": records, "reference_count": len(records),
                                             "max_image_size": args.image_size, "pycolmap": colmap.__version__,
                                             "has_cuda": colmap.has_cuda, "metric_scale_known": False})
    elif args.worker in ("probe", "batch"):
        options = colmap.PatchMatchOptions()
        options.max_image_size = args.image_size
        options.gpu_index = "0"
        options.num_threads = 1
        options.cache_size = .75
        options.num_samples = 10
        options.num_iterations = 3
        options.window_radius = 3
        options.geom_consistency = False
        options.filter = True
        options.filter_min_num_consistent = 2
        colmap.patch_match_stereo(workspace, options=options, config_path=workspace / "stereo" / f"{args.worker}.cfg")
    elif args.worker == "fusion":
        options = colmap.StereoFusionOptions()
        options.max_image_size = args.image_size
        options.num_threads = 4
        options.use_cache = True
        options.cache_size = .75
        options.min_num_pixels = 3
        # The Python default is BIN (a model directory), unlike CLI PLY default.
        colmap.stereo_fusion(args.output / "dense.ply", workspace, input_type="photometric",
                            options=options, output_type="ply")
        export_ply(args.output)


def probe_depth(args):
    import numpy as np
    prepared = json.loads((args.output / "prepared.json").read_text())
    name = prepared["probe"]["reference"]
    path = args.output / "dense" / "stereo" / "depth_maps" / f"{name}.photometric.bin"
    with path.open("rb") as stream:
        fields = []
        for _ in range(3):
            chars = bytearray()
            while True:
                character = stream.read(1)
                if not character:
                    raise ValueError("truncated depth header")
                if character == b"&":
                    break
                chars.extend(character)
            fields.append(int(chars))
        array = np.frombuffer(stream.read(), dtype=np.float32)
    if len(array) != np.prod(fields):
        raise ValueError("depth dimensions do not match body")
    valid = np.isfinite(array) & (array > 0)
    result = {"reference": name, "width": fields[0], "height": fields[1],
              "valid_depth_pixels": int(valid.sum()), "valid_fraction": float(valid.mean()),
              "median_depth_unscaled": float(np.median(array[valid])) if valid.any() else None,
              "depth_sha256": hashlib.sha256(path.read_bytes()).hexdigest()}
    save(args.output / "probe-depth.json", result)
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("reference", type=pathlib.Path)
    parser.add_argument("output", type=pathlib.Path)
    parser.add_argument("--mode", choices=["probe", "batch", "fusion"], default="probe")
    parser.add_argument("--image-size", type=int, default=640)
    parser.add_argument("--probe-reference", help="exact registered filename for a controlled one-image comparison")
    parser.add_argument("--worker", choices=["prepare", "probe", "batch", "fusion"])
    args = parser.parse_args()
    if not 128 <= args.image_size <= 640:
        parser.error("image size must be 128..640")
    if args.worker:
        worker(args); return
    args.output.mkdir(parents=True, exist_ok=True)
    result = {"mode": args.mode, "calibration_activated": False, "metric_scale_known": False,
              "robot_calls": 0, "reference": str(args.reference), "output": str(args.output)}
    try:
        if args.mode == "probe":
            if (args.output / "probe-result.json").exists():
                raise RuntimeError("refusing to overwrite previous probe evidence")
            supervised(args, "prepare", 120)
            result["stereo"] = supervised(args, "probe", 120)
            result["depth"] = probe_depth(args)
            result["qualified_for_batch"] = (result["depth"]["valid_depth_pixels"] >= 1000
                                              and result["depth"]["valid_fraction"] >= .01
                                              and result["stereo"]["peak_observed_process_gpu_mib"] > 0)
            if not result["qualified_for_batch"]:
                raise RuntimeError("probe produced insufficient positive finite depth")
        elif args.mode == "batch":
            previous = json.loads((args.output / "probe-result.json").read_text())
            if not previous.get("qualified_for_batch"):
                raise RuntimeError("one-image probe not qualified")
            if (args.output / "batch-result.json").exists():
                raise RuntimeError("refusing to overwrite previous batch evidence")
            result["stereo"] = supervised(args, "batch", 1200)
            result["fusion"] = supervised(args, "fusion", 240)
            result["cloud"] = json.loads((args.output / "fusion.json").read_text())
        else:
            result["fusion"] = supervised(args, "fusion", 240)
            result["cloud"] = json.loads((args.output / "fusion.json").read_text())
        result["completed"] = True
    except Exception as error:
        result["completed"] = False; result["error"] = str(error)
    save(args.output / f"{args.mode}-result.json", result)
    print(json.dumps(result, default=str))
    if not result["completed"]:
        raise SystemExit(2)


if __name__ == "__main__":
    main()
