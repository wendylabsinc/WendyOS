"""Export paired training captures to the existing Wendy Data capture spool.

PNG preserves the exact augmented RGB pixels used by training. LiDAR points
come from the measured selected ranges, not the clean full-resolution scan.
Acquisition timestamps are copied from the dataset, never replaced on export.
"""

import argparse
import base64
import hashlib
import io
import json
import math
from pathlib import Path
import sys

import numpy as np
from PIL import Image

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from g1_sim.camera import intrinsics
from g1_sim.data_capture import Capture, encode, transform
from g1_sim.lidar import DIRECTIONS, RAY_COUNT

try:
    from .lidar_scorer import BEAMS
    from .scorer_scene import HEIGHT, WIDTH, SceneWorld
except ImportError:
    from lidar_scorer import BEAMS
    from scorer_scene import HEIGHT, WIDTH, SceneWorld


def sha(path):
    digest = hashlib.sha256()
    with Path(path).open("rb") as f:
        for chunk in iter(lambda: f.read(1024 * 1024), b""):
            digest.update(chunk)
    return digest.hexdigest()


def _verified_path(root, filename, digest):
    relative = Path(filename)
    if relative.is_absolute() or ".." in relative.parts:
        raise ValueError("dataset artifact must remain inside dataset directory")
    path = root / relative
    if sha(path) != digest:
        raise ValueError(f"dataset checksum mismatch: {filename}")
    return path


def _calibration(room_id):
    # Construction compiles the model and computes kinematics. No renderer or
    # new sensor exposure is needed for these fixed extrinsic transforms.
    world = SceneWorld(room_id)
    try:
        model, data = world.model, world.data
        body = world.rig_body
        camera, lidar = world.camera_id, world.lidar_id
        rotation = data.xmat[body].reshape(3, 3)
        position = data.xpos[body]
        optical = data.cam_xmat[camera].reshape(3, 3) @ np.diag([1., -1., -1.])
        return {
            "camera": {"frame": "camera_optical_frame", "width": WIDTH, "height": HEIGHT,
                       "intrinsics_fx_fy_cx_cy": list(intrinsics(WIDTH, HEIGHT, float(model.cam_fovy[camera]))),
                       "distortion": [0.] * 5},
            "body_from_lidar": transform(rotation.T @ (data.site_xpos[lidar]-position),
                                          rotation.T @ data.site_xmat[lidar].reshape(3, 3)),
            "body_from_camera_optical": transform(rotation.T @ (data.cam_xpos[camera]-position),
                                                   rotation.T @ optical),
        }
    finally:
        world.close()


def _validated_calibration(calibration):
    """Check a frozen calibration without compiling or rendering its room."""
    try:
        camera = calibration["camera"]
        intr = np.asarray(camera["intrinsics_fx_fy_cx_cy"], dtype=float)
        distortion = np.asarray(camera["distortion"], dtype=float)
        if (camera["width"] != WIDTH or camera["height"] != HEIGHT
                or camera["frame"] != "camera_optical_frame"
                or intr.shape != (4,) or not np.isfinite(intr).all()
                or (intr[:2] <= 0).any() or not 0 <= intr[2] <= WIDTH or not 0 <= intr[3] <= HEIGHT
                or distortion.shape != (5,) or not np.isfinite(distortion).all()):
            raise ValueError("invalid camera calibration")
        for key in ("body_from_lidar", "body_from_camera_optical"):
            position = np.asarray(calibration[key]["position_m"], dtype=float)
            values = np.asarray(calibration[key]["rotation_row_major"], dtype=float)
            if position.shape != (3,) or values.shape != (9,) or not np.isfinite(position).all() or not np.isfinite(values).all():
                raise ValueError("invalid extrinsic calibration")
            rotation = values.reshape(3, 3)
            if not np.allclose(rotation.T @ rotation, np.eye(3), atol=1e-5) or not np.isclose(np.linalg.det(rotation), 1., atol=1e-5):
                raise ValueError("invalid calibration rotation")
    except (KeyError, TypeError) as exc:
        raise ValueError("missing or malformed frozen calibration") from exc
    return calibration


def _external_sources(root, manifest):
    required = {"camera_external_dataset.py", "imported_scene.py", "camera_dataset.py", "scorer_scene.py",
                "camera_scorer.py", "lidar_scorer.py"}
    sources = manifest.get("sources", {})
    if not required.issubset(sources):
        raise ValueError("external dataset missing capture source hashes")
    for name in sorted(required):
        if sha(Path(__file__).with_name(name)) != sources[name]:
            raise ValueError(f"external capture source differs: {name}")
        _verified_path(root, f"sources/{name}", sources[name])


def export_capture(dataset, split, output):
    root = Path(dataset)
    manifest_path = root / "manifest.json"
    manifest_sha256 = sha(manifest_path)
    manifest = json.loads(manifest_path.read_text())
    external = manifest.get("schema") == "wendy.camera-external-dataset.v1"
    if manifest.get("schema") not in {"wendy.camera-scorer-dataset.v1", "wendy.camera-external-dataset.v1"} or not manifest.get("complete"):
        raise ValueError("unsupported or incomplete camera dataset")
    if external:
        if split != "test" or set(manifest.get("splits", {})) != {"test"}:
            raise ValueError("external capture supports only its held-out test split")
        _external_sources(root, manifest)
    else:
        scene_source = Path(__file__).with_name("scorer_scene.py")
        if manifest.get("sources", {}).get("scorer_scene.py") != sha(scene_source):
            raise ValueError("scene source differs from capture; calibration cannot be reconstructed safely")
    entry = manifest["splits"][split]
    path = _verified_path(root, entry["file"], entry["sha256"])
    with np.load(path, allow_pickle=False) as archive:
        data = {key: archive[key] for key in ("observed", "images", "truth", "room", "scenario",
                                             "simulation_ns", "host_unix_ns", "world_sha256")}
    n = len(data["truth"])
    if not 1 <= n <= 10000 or data["truth"].shape != (n, 3) or data["observed"].shape != (n, len(BEAMS)):
        raise ValueError("invalid measured scan/pose shape or sample count")
    if data["images"].shape != (n, HEIGHT, WIDTH, 3) or data["images"].dtype != np.uint8:
        raise ValueError("camera images must contain original 160x90 RGB uint8 pixels")
    if not np.isfinite(data["observed"]).all() or (data["observed"] < 0).any() or not np.isfinite(data["truth"]).all():
        raise ValueError("non-finite or invalid measurement")
    for key in ("room", "scenario", "world_sha256"):
        if data[key].shape != (n,) or data[key].dtype.kind not in ("U", "S"):
            raise ValueError(f"invalid {key}")
        data[key] = data[key].astype(str)
    for key in ("simulation_ns", "host_unix_ns"):
        if data[key].shape != (n,) or data[key].dtype.kind not in ("i", "u") or (data[key] < 0).any():
            raise ValueError(f"invalid acquisition timestamp: {key}")
    if (np.diff(data["simulation_ns"]) < 0).any():
        raise ValueError("simulation time reverses within dataset split")
    known = {}
    for room_id in np.unique(data["room"]):
        room = manifest["rooms"][str(room_id)]
        geometry_path = _verified_path(root, room["geometry_file"], room["geometry_sha256"])
        geometry = json.loads(geometry_path.read_text())
        calibration = _validated_calibration(room.get("calibration")) if external else _calibration(str(room_id))
        known[str(room_id)] = {"geometry": geometry, "sha256": hashlib.sha256(encode(geometry)).hexdigest(),
                               "calibration": calibration, "calibration_sha256": hashlib.sha256(encode(calibration)).hexdigest(),
                               "source": {key: room[key] for key in ("source_name", "source_sha256", "provenance") if key in room},
                               "source_geometry_sha256": room["geometry_sha256"]}
    capture = Capture(output, max_frames=n)
    try:
        for room_id, room in known.items():
            capture.write("geometry", {"room_id": room_id, "map_sha256": room["sha256"],
                                       "source_dataset_sha256": manifest_sha256,
                                       "source_geometry_sha256": room["source_geometry_sha256"],
                                       "calibration_sha256": room["calibration_sha256"], **room["source"],
                                       "geometry": room["geometry"]}, 0, 0)
        for index in range(n):
            room_id = str(data["room"][index])
            known_room = known[room_id]
            measured = data["observed"][index]
            valid = measured > 0
            xyz = (DIRECTIONS[BEAMS[valid]] * measured[valid, None]).astype("<f4")
            image = io.BytesIO()
            Image.fromarray(data["images"][index]).save(image, format="PNG")
            x, y, yaw = map(float, data["truth"][index])
            c, s = math.cos(yaw), math.sin(yaw)
            calibration = known_room["calibration"]
            body_rotation = np.array([[c, -s, 0.], [s, c, 0.], [0., 0., 1.]])
            body_position = np.array([x, y, 1.])
            world_transforms = {"world_from_body": transform(body_position, body_rotation)}
            for name in ("lidar", "camera_optical"):
                local = calibration[f"body_from_{name}"]
                local_rotation = np.array(local["rotation_row_major"]).reshape(3, 3)
                world_transforms[f"world_from_{name}"] = transform(
                    body_position + body_rotation @ local["position_m"], body_rotation @ local_rotation)
            payload = {
                "synthetic": True, "room_id": room_id, "scenario": str(data["scenario"][index]),
                "map_sha256": known_room["sha256"], "world_sha256": str(data["world_sha256"][index]),
                "clock": "MUJOCO_SIMULATION", "clock_scope": f"{capture.run_id}/0",
                "acquisition_host": {"unix_ns": int(data["host_unix_ns"][index]),
                                     "boottime_ns": None, "boot_id": None},
                "source_dataset_sha256": manifest_sha256, "source_split": split, "source_sample_index": index,
                "source_calibration_sha256": known_room["calibration_sha256"],
                "training_conditions": manifest.get("training_conditions"),
                "camera": {**calibration["camera"], "encoding": "png", "lossless": True,
                           "data_base64": base64.b64encode(image.getvalue()).decode()},
                "lidar": {"frame": "lidar_link", "encoding": "xyz-float32-le", "count": len(xyz),
                          "ray_count": RAY_COUNT, "ray_indices": BEAMS[valid].tolist(),
                          "selected_ray_indices": BEAMS.tolist(), "data_base64": base64.b64encode(xyz.tobytes()).decode()},
                "calibration": calibration,
                "labels": {"usage": "ground truth for training/evaluation only", **world_transforms},
                "sensor_model": "paired instantaneous synthetic exposures; measured ranges and augmented RGB preserved",
            }
            capture.write("sample", payload, int(data["simulation_ns"][index]), 0)
            capture.frames += 1
    except BaseException as exc:
        capture.close(exc)
        raise
    capture.close()
    return json.loads((capture.path/"manifest.json").read_text())


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--dataset", required=True)
    parser.add_argument("--split", choices=("train", "validation", "calibration", "test"), required=True)
    parser.add_argument("--output", required=True, help="new output directory")
    args = parser.parse_args()
    print(json.dumps(export_capture(args.dataset, args.split, args.output), indent=2))


if __name__ == "__main__":
    main()
