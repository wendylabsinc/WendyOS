"""Estimate one planar Go2 pose from a timestamped, recorded RGB image and XYZ scan."""
import argparse
import hashlib
import json
from pathlib import Path

import numpy as np

import agreement
import onnxruntime as ort
from PIL import Image


def scan_rings(xyz, profile):
    """Project lidar-frame XYZ (forward, left, up) to the simulated receiver layout."""
    if xyz.ndim != 2 or xyz.shape[1] != 3:
        raise ValueError("Expected N x 3 points in the LiDAR frame")
    xyz = xyz[np.isfinite(xyz).all(axis=1)]
    distance = np.linalg.norm(xyz, axis=1)
    lo, hi = profile["range_m"]
    valid = (distance >= lo) & (distance <= hi)
    xyz, distance = xyz[valid], distance[valid]
    elevations = np.asarray(profile["elevations_deg"])
    angles = np.asarray(profile["azimuth_deg"])
    if not len(xyz):
        raise ValueError("No valid LiDAR returns")
    azimuth = np.degrees(np.arctan2(xyz[:,1],xyz[:,0]))
    elevation = np.degrees(np.arctan2(xyz[:,2],np.hypot(xyz[:,0],xyz[:,1])))
    delta = np.abs(elevation[:,None]-elevations)
    row = delta.argmin(axis=1)
    # The source simulator uses 2.5 degree rings, of which three were retained.
    keep = delta[np.arange(len(xyz)),row] <= 1.25
    col = np.rint((azimuth-angles[0])/(angles[1]-angles[0])).astype(int)%len(angles)
    ranges = np.full((len(elevations),len(angles)),np.inf,dtype=np.float32)
    np.minimum.at(ranges,(row[keep],col[keep]),distance[keep])
    if not np.isfinite(ranges).any(axis=1).all():
        raise ValueError("One or more required elevation rings have no returns")
    ranges[~np.isfinite(ranges)] = 0
    return ranges


def predict_pose(path, digest, inputs):
    model = path.read_bytes()
    if hashlib.sha256(model).hexdigest() != digest:
        raise ValueError(f"{path.name} differs from the evaluated model")
    runtime = ort.InferenceSession(model, providers=["CPUExecutionProvider"])
    return agreement.decode(runtime.run(["xy_cos_sin_yaw"], inputs)[0][0])


def coordinates(pose):
    return dict(x_m=float(pose[0]), y_m=float(pose[1]), yaw_deg=float(np.degrees(pose[2])))


def infer(model_dir, image, cloud, capture):
    report = json.loads((model_dir/"report.json").read_text())
    if (capture["frame"],capture["room_sha256"]) != (report["frame"],report["room_sha256"]):
        raise ValueError("The capture and model room identities differ")
    if capture["source"] not in ("simulation","physical_replay") or capture.get("lidar_axes") != ["forward","left","up"]:
        raise ValueError("Specify the capture source and LiDAR axes")
    stamps = np.array([capture["rgb_timestamp_s"],capture["lidar_timestamp_s"]],dtype=float)
    if not np.isfinite(stamps).all() or abs(stamps[0]-stamps[1]) > .05:
        raise ValueError("RGB and LiDAR timestamps must be on the same clock within 50 ms")
    if image.width*9 != image.height*16:
        raise ValueError("Expected the virtual Go2 16:9 rectified front view")
    rgb = np.asarray(image.convert("RGB").resize((128,72),Image.Resampling.LANCZOS))
    ranges = scan_rings(cloud,report["sensor_profile"])
    rgb_input = {"front_rgb": rgb.transpose(2, 0, 1)[None]}
    lidar_input = {"lidar_m": ranges[None]}
    fused = predict_pose(model_dir/"go2-fusion.onnx", report["model_sha256"], rgb_input | lidar_input)
    result = dict(source=capture["source"], frame=report["frame"], room_sha256=report["room_sha256"],
                  model_sha256=report["model_sha256"], **coordinates(fused),
                  capture_skew_ms=float(1000*abs(stamps[0]-stamps[1])), physical_accuracy_measured=False)
    digests = report.get("model_digests")
    if digests is not None:
        camera = predict_pose(model_dir/"go2-rgb.onnx", digests["rgb"], rgb_input)
        lidar = predict_pose(model_dir/"go2-lidar.onnx", digests["lidar"], lidar_input)
        result["sensor_poses"] = {"rgb": coordinates(camera), "lidar": coordinates(lidar)}
        result["agreement"] = dict(**agreement.comparison(camera, lidar),
                                   max_position_delta_m=agreement.POSITION_M, max_heading_delta_deg=agreement.HEADING_DEG)
    return result


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("model_dir","rgb","xyz","capture"):
        parser.add_argument(name,type=Path)
    args = parser.parse_args()
    with Image.open(args.rgb) as image:
        result = infer(args.model_dir,image,np.load(args.xyz,allow_pickle=False),json.loads(args.capture.read_text()))
    print(json.dumps(result,allow_nan=False))
