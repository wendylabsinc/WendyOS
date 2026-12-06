"""Capture synchronized fixed and robot camera RGB-D on the Go2 walking route."""

import argparse
import json
import math
import os
import tempfile
from pathlib import Path

import mujoco
import numpy as np
from PIL import Image

from capture import DURATION, make_sim, sha256, step
from perception_sensors import RobotSensors, SCHEMA as SENSOR_SCHEMA


CAMERAS = ("ip_camera", "go2_front")
DEFAULT_TIMES = (0, 2, 6, 9, 11, 14, 17)
OBJECTS = (
    *((f"case{i}", f"caseband{i}") for i in range(4)),
    *((f"rack_box{i}",) for i in range(3)),
)


def write_json(path, value):
    path.write_text(json.dumps(value, allow_nan=False, indent=2) + "\n")


def camera_parameters(model, data, name, width, height):
    camera = model.camera(name).id
    # The test room uses centered perspective cameras specified by vertical FOV.
    # Use pixel centers at integer coordinates, including the half-pixel offset.
    focal = height / (2 * math.tan(math.radians(model.cam_fovy[camera]) / 2))
    intrinsics = dict(width=width, height=height, fx=focal, fy=focal,
                      cx=(width - 1) / 2, cy=(height - 1) / 2)
    # MuJoCo cameras look down -Z with +Y up. Optical axes have +Z forward and +Y down.
    world_from_camera = np.eye(4)
    world_from_camera[:3, :3] = data.cam_xmat[camera].reshape(3, 3) @ np.diag([1, -1, -1])
    world_from_camera[:3, 3] = data.cam_xpos[camera]
    return intrinsics, world_from_camera


def evaluation_objects(model, data):
    """Build instance labels for the scorer. Cases and their trim share one ID."""
    labels = np.zeros(model.ngeom, dtype=np.uint8)
    objects = []
    for label, names in enumerate(OBJECTS, start=1):
        ids = [model.geom(name).id for name in names]
        labels[ids] = label
        objects.append(dict(id=label, name=names[0], center_world_m=data.geom_xpos[ids[0]].tolist(),
                            half_extents_m=model.geom_size[ids[0]].tolist()))
    return labels, objects


def save_frame(model, data, renderer, camera, index, out, truth_labels):
    frame_id = f"{index:04d}_{camera}"
    renderer.update_scene(data, camera=camera)
    rgb = Path("rgb", frame_id + ".png")
    depth = Path("depth", frame_id + ".npy")
    Image.fromarray(renderer.render()).save(out / rgb)
    renderer.enable_depth_rendering()
    try:
        depth_m = renderer.render()
    finally:
        renderer.disable_depth_rendering()
    far = model.stat.extent * model.vis.map.zfar
    # The perspective depth buffer returns the far clip distance for the sky.
    depth_m[(~np.isfinite(depth_m)) | (depth_m >= far * .9999) | (depth_m <= 0)] = 0
    np.save(out / depth, depth_m, allow_pickle=False)
    if truth_labels is not None:
        renderer.enable_segmentation_rendering()
        try:
            segmentation = renderer.render()
        finally:
            renderer.disable_segmentation_rendering()
        geom = segmentation[:, :, 1] == int(mujoco.mjtObj.mjOBJ_GEOM)
        labels = np.zeros(geom.shape, dtype=np.uint8)
        labels[geom] = truth_labels[segmentation[:, :, 0][geom]]
        Image.fromarray(labels).save(out / "truth" / (frame_id + ".png"))
    intrinsics, transform = camera_parameters(model, data, camera, renderer.width, renderer.height)
    return dict(id=frame_id, camera=camera, time_s=float(data.time), rgb=rgb.as_posix(),
                depth=depth.as_posix(), rgb_sha256=sha256(out / rgb), depth_sha256=sha256(out / depth),
                intrinsics=intrinsics, world_from_camera=transform.tolist())


def capture(scene, out, times=DEFAULT_TIMES, width=640, height=360, truth=False, sensor_seed=None,
            *, step_fn=step, cameras=CAMERAS, on_truth_frame=None):
    if not times or any(not math.isfinite(t) or not 0 <= t <= DURATION for t in times):
        raise ValueError(f"capture times must be between 0 and {DURATION} seconds")
    if width <= 0 or height <= 0:
        raise ValueError("capture dimensions must be positive")
    if out.exists():
        raise FileExistsError(f"choose a new capture directory: {out}")
    sim, owner = make_sim(scene)
    model = sim.model
    steps = [round(t / model.opt.timestep) for t in times]
    if steps != sorted(set(steps)):
        raise ValueError("capture times must refer to distinct, increasing simulation steps")
    sample = mujoco.MjData(model)
    out.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(prefix=".perception-", dir=out.parent) as temporary:
        # Install frames.json and its media together after all samples are written.
        work = Path(temporary) / "capture"
        (work / "rgb").mkdir(parents=True)
        (work / "depth").mkdir()
        labels = None
        if truth:
            (work / "truth").mkdir()
            labels, objects = evaluation_objects(model, sim.data)
            write_json(work / "truth/objects.json", {"objects": objects})
        frames = []
        current = 0
        sensors = RobotSensors(sim, sensor_seed) if sensor_seed is not None else None
        if sensors:
            sensors.sample(0)
        with mujoco.Renderer(model, height=height, width=width) as renderer:
            for index, target in enumerate(steps):
                while current < target:
                    step_fn(sim, owner)
                    current += 1
                    if sensors:
                        sensors.sample(current)
                # mj_step advances qpos last. Recompute derived camera and geom poses
                # at this exact time without disturbing the controller's warm start.
                sample.qpos[:] = sim.data.qpos
                sample.mocap_pos[:] = sim.data.mocap_pos
                sample.mocap_quat[:] = sim.data.mocap_quat
                sample.time = sim.data.time
                mujoco.mj_forward(model, sample)
                for camera in cameras:
                    frame = save_frame(model, sample, renderer, camera, index, work, labels)
                    frames.append(frame)
                    if truth and on_truth_frame is not None:
                        on_truth_frame(model, sample, frame, work)
        sensor_info = {}
        if sensors:
            # Keep measured poses beyond the final exposure for clock-offset trials.
            last_tick = current + math.ceil(.25 / model.opt.timestep)
            while current < last_tick or current % sensors.pose_stride:
                step_fn(sim, owner)
                current += 1
                sensors.sample(current)
            path = work / "sensors.npz"
            sensors.write(path)
            sensor_info = dict(sensors=path.name, sensors_sha256=sha256(path), sensors_schema=SENSOR_SCHEMA)
        write_json(work / "frames.json", {
            **sensor_info,
            "version": 1,
            "clock": "MuJoCo simulation seconds",
            "world_frame": "MuJoCo room, metres, +Z up",
            "camera_frame": "optical, +X right, +Y down, +Z forward",
            "depth_encoding": "float32 optical Z in metres, 0 invalid",
            "pose_source": "simulator camera transform at exposure",
            "scene_sha256": sha256(scene),
            "policy_sha256": sha256(scene.parent / "policy/policy.onnx"),
            "frames": frames,
        })
        os.rename(work, out)
    return frames


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--scene", required=True, type=Path, help="prepared Go2 scene.xml")
    parser.add_argument("--out", required=True, type=Path, help="new capture directory")
    parser.add_argument("--times", default=DEFAULT_TIMES,
                        type=lambda text: [float(t) for t in text.split(",")],
                        help="comma-separated simulation times in seconds")
    parser.add_argument("--width", type=int, default=640)
    parser.add_argument("--height", type=int, default=360)
    parser.add_argument("--truth", action="store_true", help="save instance masks for the evaluator")
    parser.add_argument("--sensor-seed", type=int, help="record simulated Go2 odometry (50 Hz) and noisy LiDAR (5 Hz)")
    args = parser.parse_args()
    frames = capture(args.scene, args.out, args.times, args.width, args.height, args.truth, args.sensor_seed)
    print(f"Captured {len(frames)} frames in {args.out}")


if __name__ == "__main__":
    main()
