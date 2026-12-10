"""Bounded localization datasets from one copied MuJoCo state.

This observes synthetic exposures, never commands a robot. Import the JSONL
spool into Wendy Data with tools/capture-ingest.
"""

import argparse
import base64
import hashlib
import io
import json
import math
import os
from pathlib import Path
import threading
import time
from types import SimpleNamespace
import uuid

import mujoco
import numpy as np
from PIL import Image

from .camera import intrinsics
from .lidar import Lidar
from .scene import GEOM_TYPES

SCHEMA = "wendy.sim-localization.v1"
MAX_PACKET = 128 * 1024
WIDTH, HEIGHT = 320, 180


def encode(value):
    return json.dumps(value, separators=(",", ":"), allow_nan=False).encode()


def host_clock():
    # Do not label macOS monotonic time as Linux CLOCK_BOOTTIME.
    clock = getattr(time, "CLOCK_BOOTTIME", None)
    boot_path = Path("/proc/sys/kernel/random/boot_id")
    return {"unix_ns": time.time_ns(), "monotonic_ns": time.monotonic_ns(),
            "boottime_ns": time.clock_gettime_ns(clock) if clock is not None else None,
            "boot_id": boot_path.read_text().strip() if boot_path.exists() else None}


def transform(position, rotation):
    return {"position_m": np.asarray(position).tolist(),
            "rotation_row_major": np.asarray(rotation).reshape(9).tolist()}


def geometry(model, data):
    """The actual raycast world, including mesh vertices and movable props."""
    geoms = []
    for i in range(model.ngeom):
        if model.geom_group[i] != 0:
            continue
        g = {"name": mujoco.mj_id2name(model, mujoco.mjtObj.mjOBJ_GEOM, i),
             "type": GEOM_TYPES[int(model.geom_type[i])],
             "size_m": model.geom_size[i].tolist(),
             "world_from_geom": transform(data.geom_xpos[i], data.geom_xmat[i])}
        if g["type"] == "mesh":
            mesh = model.geom_dataid[i]
            v, f = model.mesh_vertadr[mesh], model.mesh_faceadr[mesh]
            g["vertices_m"] = model.mesh_vert[v:v + model.mesh_vertnum[mesh]].tolist()
            g["faces"] = model.mesh_face[f:f + model.mesh_facenum[mesh]].tolist()
        geoms.append(g)
    return {"frame": "simulation_world", "units": "metres", "up": "Z", "geoms": geoms}


class Capture:
    def __init__(self, path, *, max_frames=120, max_bytes=64 * 1024**2):
        if not 1 <= max_frames <= 10000 or not MAX_PACKET <= max_bytes <= 1024**3:
            raise ValueError("capture bounds require 1..10000 frames and 128 KiB..1 GiB")
        self.path = Path(path)
        self.path.mkdir(parents=True, exist_ok=False)
        self.file = (self.path / "records.jsonl").open("xb")
        self.run_id = uuid.uuid4().hex
        self.max_frames, self.max_bytes = max_frames, max_bytes
        self.frames = self.records = self.bytes = self.skipped = 0
        self.digest = hashlib.sha256()
        self.maps = set()
        self.last = None
        self.renderer = self.model = self.data = self.lidar = None
        self.closed = False
        self.error = None

    def write(self, kind, payload, stamp, epoch):
        row = {"schema": SCHEMA, "run_id": self.run_id, "sequence": self.records,
               "kind": kind, "epoch": epoch, "simulation_ns": stamp, "payload": payload}
        raw = encode(row) + b"\n"
        if len(raw) > MAX_PACKET:
            raise ValueError("sample exceeds 128 KiB; capture stopped without truncation")
        if self.bytes + len(raw) > self.max_bytes:
            raise ValueError("capture byte budget exhausted")
        self.file.write(raw)
        self.file.flush()
        os.fsync(self.file.fileno())
        self.digest.update(raw)
        self.bytes += len(raw)
        self.records += 1

    def sample(self, runtime):
        if self.closed or self.frames >= self.max_frames:
            return False
        # All modalities and labels use one snapshot. Rendering/raycasting
        # run on its private MjData, outside the live physics lock.
        with runtime.observation_lock, runtime.lock:
            sim = runtime.sim
            if sim.mode in {"paused", "fault"}:
                self.skipped += 1
                return False
            model = sim.model
            if self.model is not model:
                if self.renderer is not None:
                    self.renderer.close()
                self.model = model
                self.data = mujoco.MjData(model)
                self.signature = mujoco.mjtState.mjSTATE_INTEGRATION
                self.integration_state = np.empty(mujoco.mj_stateSize(model, self.signature))
                self.renderer = None
                self.lidar = Lidar(seed=runtime.seed)
            mujoco.mj_getState(model, sim.data, self.integration_state, self.signature)
            mujoco.mj_setState(model, self.data, self.integration_state, self.signature)
            epoch, generation = sim.epoch, runtime.observation_generation
            stamp = round(float(self.data.time) * 1_000_000_000)
            identity = (epoch, generation, stamp)
            if identity == self.last:
                self.skipped += 1
                return False
            host = host_clock()
            source_digest = getattr(runtime, "source_digest", "")
        mujoco.mj_forward(model, self.data)
        camera = mujoco.mj_name2id(model, mujoco.mjtObj.mjOBJ_CAMERA, "front")
        lidar_id = mujoco.mj_name2id(model, mujoco.mjtObj.mjOBJ_SITE, "lidar")
        body = mujoco.mj_name2id(model, mujoco.mjtObj.mjOBJ_BODY, "pelvis")
        if min(camera, lidar_id, body) < 0:
            raise ValueError("capture requires front camera, lidar site and pelvis body")
        world = geometry(model, self.data)
        map_id = hashlib.sha256(encode(world)).hexdigest()
        sampler = SimpleNamespace(model=model, data=self.data, lidar_id=lidar_id,
                                  epoch=epoch, wall_timestamp_ns=host["unix_ns"],
                                  geom_group=np.array([1, 0, 0, 0, 0, 0], dtype=np.uint8))
        scan = self.lidar.sample(sampler)
        if self.renderer is None:
            self.renderer = mujoco.Renderer(model, height=HEIGHT, width=WIDTH)
        self.renderer.update_scene(self.data, camera=camera)
        rgb = self.renderer.render()
        image = io.BytesIO()
        Image.fromarray(rgb).save(image, format="JPEG", quality=80)
        points = scan["xyz"].astype("<f4", copy=False)
        # MuJoCo: X right/Y up/-Z forward. Optical: X right/Y down/Z forward.
        optical_rotation = self.data.cam_xmat[camera].reshape(3, 3) @ np.diag([1., -1., -1.])
        body_rotation = self.data.xmat[body].reshape(3, 3)
        body_position = self.data.xpos[body]
        if map_id not in self.maps:
            self.write("geometry", {"map_sha256": map_id, "geometry": world}, stamp, epoch)
            self.maps.add(map_id)
        payload = {
            "synthetic": True, "generation": generation, "map_sha256": map_id,
            "acquisition_host": host, "source_digest": source_digest,
            "clock": "MUJOCO_SIMULATION", "clock_scope": f"{self.run_id}/{epoch}",
            "sensor_model": "instantaneous ideal rays and global-shutter pinhole; no rolling scan",
            "producer": {"mujoco_version": mujoco.__version__, "seed": runtime.seed,
                         "capture_source_sha256": hashlib.sha256(Path(__file__).read_bytes()).hexdigest()},
            "calibration": {
                "body_from_lidar": transform(
                    body_rotation.T @ (self.data.site_xpos[lidar_id] - body_position),
                    body_rotation.T @ self.data.site_xmat[lidar_id].reshape(3, 3)),
                "body_from_camera_optical": transform(
                    body_rotation.T @ (self.data.cam_xpos[camera] - body_position),
                    body_rotation.T @ optical_rotation)},
            "camera": {"encoding": "jpeg", "width": WIDTH, "height": HEIGHT,
                       "intrinsics_fx_fy_cx_cy": list(intrinsics(WIDTH, HEIGHT, float(model.cam_fovy[camera]))),
                       "distortion": [0., 0., 0., 0., 0.],
                       "data_base64": base64.b64encode(image.getvalue()).decode()},
            "lidar": {"frame": "lidar_link", "encoding": "xyz-float32-le",
                      "count": len(points), "ray_count": self.lidar.ray_count,
                      "ray_indices": scan["ray_indices"].tolist(),
                      "data_base64": base64.b64encode(points.tobytes()).decode()},
            "labels": {"usage": "ground truth for training/evaluation only",
                       "world_from_body": transform(self.data.xpos[body], self.data.xmat[body]),
                       "world_from_lidar": transform(self.data.site_xpos[lidar_id], self.data.site_xmat[lidar_id]),
                       "world_from_camera_optical": transform(self.data.cam_xpos[camera], optical_rotation)},
        }
        self.write("sample", payload, stamp, epoch)
        self.last = identity
        self.frames += 1
        return True

    def close(self, error=None):
        if self.closed:
            return
        self.closed = True
        self.error = str(error) if error else None
        self.file.close()
        if self.renderer is not None:
            self.renderer.close()
        manifest = {"schema": SCHEMA, "run_id": self.run_id, "complete": error is None,
                    "error": self.error, "frames": self.frames, "records": self.records,
                    "bytes": self.bytes, "sha256": self.digest.hexdigest(),
                    "skipped_duplicate_or_paused": self.skipped,
                    "max_frames": self.max_frames, "max_bytes": self.max_bytes}
        with (self.path / "manifest.json").open("xb") as f:
            f.write(encode(manifest) + b"\n")
            f.flush()
            os.fsync(f.fileno())


class RuntimeCapture:
    """One bounded capture worker. No disk or GL work on the physics thread."""
    def __init__(self, runtime, path, *, max_frames=120):
        self.runtime, self.path, self.max_frames = runtime, path, max_frames
        self.result = {"state": "pending", "path": str(path), "frames": 0}

    def run(self):
        capture = None
        error = None
        try:
            capture = Capture(self.path, max_frames=self.max_frames)
            self.result["state"] = "capturing"
            while not self.runtime.stop_event.is_set() and capture.frames < capture.max_frames:
                capture.sample(self.runtime)
                self.result["frames"] = capture.frames
                self.runtime.stop_event.wait(.5)
        except Exception as exc:
            error = exc
        finally:
            if capture is not None:
                try:
                    capture.close(error)
                except Exception as exc:
                    error = exc
            self.result.update(state="failed" if error else "finalized", error=str(error) if error else None)


def fixture_runtime():
    # Asset-free sensor rig for repeatable pipeline tests, not robot dynamics.
    model = mujoco.MjModel.from_xml_string("""<mujoco>
      <visual><global offwidth="320" offheight="180"/></visual>
      <worldbody><light pos="0 0 5"/>
        <geom name="floor" type="plane" size="6 6 .1" rgba=".5 .5 .5 1"/>
        <geom name="east" type="box" pos="4 0 1.5" size=".1 4 1.5" rgba=".8 .2 .1 1"/>
        <geom name="west" type="box" pos="-4 0 1.5" size=".1 4 1.5"/>
        <geom name="north" type="box" pos="0 4 1.5" size="4 .1 1.5"/>
        <geom name="south" type="box" pos="0 -4 1.5" size="4 .1 1.5"/>
        <geom name="box" type="box" pos="2 1 .5" size=".4 .3 .5" rgba=".1 .7 .2 1"/>
        <body name="pelvis" mocap="true" pos="0 0 1">
          <site name="lidar" pos=".1 0 .1"/>
          <camera name="front" pos=".15 0 .2" xyaxes="0 -1 0 0 0 1" fovy="60"/>
        </body>
      </worldbody></mujoco>""")
    data = mujoco.MjData(model)
    mujoco.mj_forward(model, data)
    return SimpleNamespace(sim=SimpleNamespace(model=model, data=data, epoch=0, mode="fixture"),
                           lock=threading.RLock(), observation_lock=threading.RLock(),
                           observation_generation=0, seed=0, source_digest="asset-free-sensor-rig-v1")


def main():
    parser = argparse.ArgumentParser(description="Capture a synthetic MuJoCo localization dataset")
    parser.add_argument("--output", required=True, help="new output directory")
    parser.add_argument("--frames", type=int, default=20)
    args = parser.parse_args()
    runtime = fixture_runtime()
    capture = Capture(args.output, max_frames=args.frames)
    try:
        for i in range(args.frames):
            # Only this offline fixture uses scripted mocap placement.
            runtime.sim.data.time = i / 10
            runtime.sim.data.mocap_pos[0] = [.5 * math.sin(i / 10), 0, 1]
            capture.sample(runtime)
    except BaseException as exc:
        capture.close(exc)
        raise
    capture.close()
    print((capture.path / "manifest.json").read_text())


if __name__ == "__main__":
    main()
