"""MuJoCo sensor generation; simulator state stays on this side of the API.

Capture a private integration snapshot while holding the physics lock, then
render it outside that lock. Construct, render and close SensorRenderer on ONE
dedicated worker thread. Neither RGBDFrame nor its calibration exposes a true
world pose, object identifier, segmentation image or target geometry.
"""

from __future__ import annotations

import copy
from dataclasses import dataclass
import hashlib
import json
import math
import threading
import time

import mujoco
import numpy as np

from .perception import RGBDFrame


def _mount(position, rotation):
    result = np.eye(4)
    result[:3, :3], result[:3, 3] = rotation, position
    return result.tolist()


CAMERA_SPECS = {
    "scout": {"body_name": "cf0", "fovy": 90.,
        "body_from_optical": _mount([0, 0, -.035], np.diag([1., -1., -1.]))},
    "inspector": {"body_name": "inspector/base", "fovy": 70.,
        "body_from_optical": _mount([.40, 0, .04], [[0, 0, 1], [-1, 0, 0], [0, -1, 0]])},
}
STATE_SIGNATURE = mujoco.mjtState.mjSTATE_INTEGRATION


def camera_calibration(sensor, width=160, height=120, camera_specs=None):
    specs = CAMERA_SPECS if camera_specs is None else camera_specs
    spec = specs[sensor]
    focal = height/(2*math.tan(math.radians(spec["fovy"])/2))
    result = {"schema": "wendy.rgbd-calibration.v1", "sensor": sensor,
        "width": width, "height": height,
        "intrinsics_fx_fy_cx_cy": [focal, focal, (width-1)/2, (height-1)/2],
        "distortion": [0., 0., 0., 0., 0.], "depth_convention": "optical_z_metres",
        "body_from_optical": copy.deepcopy(spec["body_from_optical"]),
        "frame": f"{sensor}_camera_optical", "optical_axes": "x right, y down, z forward"}
    result["sha256"] = hashlib.sha256(json.dumps(result, sort_keys=True, separators=(",", ":")).encode()).hexdigest()
    return result


@dataclass(frozen=True)
class SensorSnapshot:
    """Private renderer input, never a detector/recorded sensor observation."""
    model_identity: int
    integration: np.ndarray
    stamp: dict


def capture_snapshot(model, data, *, epoch, host_unix_ns, capture_id, host_monotonic_ns=None):
    """Caller holds the physics lock and supplies the original host timestamp."""
    state = np.empty(mujoco.mj_stateSize(model, STATE_SIGNATURE))
    mujoco.mj_getState(model, data, state, STATE_SIGNATURE)
    state.flags.writeable = False
    return SensorSnapshot(id(model), state, {
        "epoch": epoch, "simulation_ns": round(float(data.time)*1e9),
        "host_unix_ns": host_unix_ns, "host_acquisition_monotonic_ns": time.monotonic_ns() if host_monotonic_ns is None else host_monotonic_ns, "capture_id": capture_id})


class SensorRenderer:
    def __init__(self, model, *, width=160, height=120, camera_specs=None):
        self.owner = threading.get_ident()
        self.model = model
        self.data = mujoco.MjData(model)
        self.integration = np.empty(mujoco.mj_stateSize(model, STATE_SIGNATURE))
        self.specs = copy.deepcopy(CAMERA_SPECS if camera_specs is None else camera_specs)
        self.calibrations = {name: camera_calibration(name, width, height, self.specs) for name in self.specs}
        self.body_ids = {name: model.body(spec["body_name"]).id for name, spec in self.specs.items()}
        self.renderer = mujoco.Renderer(model, height=height, width=width)
        self.option = mujoco.MjvOption()
        self.option.geomgroup[:] = 1
        self.option.geomgroup[3] = 0  # hide duplicated robot collision proxies
        self.closed = False

    def _require_owner(self):
        if threading.get_ident() != self.owner:
            raise RuntimeError("SensorRenderer must be created, used and closed on its GL owner thread")
        if self.closed:
            raise RuntimeError("SensorRenderer is closed")

    def render(self, snapshot: SensorSnapshot, sensor):
        self._require_owner()
        if snapshot.model_identity != id(self.model):
            raise ValueError("snapshot belongs to another model")
        if not np.isfinite(snapshot.integration).all():
            raise ValueError("non-finite sensor acquisition state")
        # The Python MuJoCo binding requires a writable buffer even though
        # mj_setState only reads it. Keep the cross-thread snapshot immutable.
        np.copyto(self.integration, snapshot.integration)
        mujoco.mj_setState(self.model, self.data, self.integration, STATE_SIGNATURE)
        mujoco.mj_forward(self.model, self.data)
        spec = self.specs[sensor]
        body = self.body_ids[sensor]
        body_rotation = self.data.xmat[body].reshape(3, 3)
        mount = np.asarray(spec["body_from_optical"])
        # True transforms generate the synthetic exposure only. The returned
        # frame contains the static mount, not either world transform below.
        rotation = body_rotation @ mount[:3, :3]
        position = self.data.xpos[body] + body_rotation @ mount[:3, 3]
        self.renderer.disable_depth_rendering()
        self.renderer.update_scene(self.data, scene_option=self.option)
        near = float(self.model.vis.map.znear*self.model.stat.extent)
        far = float(self.model.vis.map.zfar*self.model.stat.extent)
        for camera in self.renderer.scene.camera:
            camera.pos[:] = position
            camera.forward[:] = rotation[:, 2]
            camera.up[:] = -rotation[:, 1]
            camera.frustum_near, camera.frustum_far = near, far
            camera.frustum_top = near*math.tan(math.radians(spec["fovy"])/2)
            camera.frustum_bottom = -camera.frustum_top
            camera.frustum_center = camera.frustum_width = 0
            camera.orthographic = 0
        rgb = self.renderer.render().copy()
        self.renderer.enable_depth_rendering()
        try:
            depth = self.renderer.render().copy()
        finally:
            self.renderer.disable_depth_rendering()
        return RGBDFrame(rgb, depth, self.calibrations[sensor], {**snapshot.stamp, "sensor": sensor})

    def close(self):
        if self.closed:
            return
        self._require_owner()
        self.renderer.close()
        self.closed = True

    def __enter__(self):
        return self

    def __exit__(self, *_):
        self.close()
