"""Optional continuous mapping observer for the G1 simulator.

This worker copies a sensor state, then releases the physics lock before any
raycasting, rendering, map work or recording. It has no command path. Odometry is
integrated from simulated body velocity/gyro with declared bias, starting at an
unknown origin; absolute simulator XY and model geometry never enter mapping.
"""

import base64
import copy
import io
import os
from pathlib import Path
import time
from types import SimpleNamespace

import mujoco
import numpy as np
from PIL import Image

from .background_mapping import BackgroundMapper
from .camera import intrinsics
from .data_capture import host_clock, transform
from .lidar import Lidar
from .mapping_recording import LiveRecorder


class IntegratedOdometry:
    def __init__(self):
        self.epoch = None
        self.time = None
        self.pose = np.zeros(3)
        self.generation = -1

    def update(self, epoch, stamp, body_velocity, yaw_rate):
        if self.epoch != epoch:
            self.epoch, self.time, self.pose = epoch, stamp, np.zeros(3)
            self.generation += 1
            return self.pose.copy(), 0.
        dt = (stamp-self.time)/1e9
        if dt <= 0:
            raise ValueError("odometry acquisition time reversed")
        if dt > 2.:
            self.generation += 1
            self.time, self.pose = stamp, np.zeros(3)
            return self.pose.copy(), 0.
        yaw_delta = (float(yaw_rate)+.0002)*dt
        yaw = self.pose[2]+yaw_delta/2
        c, s = np.cos(yaw), np.sin(yaw)
        velocity = np.asarray(body_velocity[:2]) + [.001, -.001]
        self.pose[:2] += np.array([[c, -s], [s, c]]) @ velocity*dt
        self.pose[2] = (self.pose[2]+yaw_delta+np.pi) % (2*np.pi)-np.pi
        self.time = stamp
        return self.pose.copy(), .02


class MeasuredSampler:
    def __init__(self):
        self.model = self.data = self.renderer = None
        self.odometry = IntegratedOdometry()
        self.last = None
        self.lidar = Lidar()
        self.dropout = 0.
        self.floor_height = None
        self.floor_generation = None

    def capture(self, runtime):
        with runtime.observation_lock, runtime.lock:
            sim = runtime.sim
            settings = getattr(runtime, "sensor_settings", {})
            if sim.mode in {"paused", "fault"} or not settings.get("lidar_enabled", True):
                return None
            if self.model is not sim.model:
                if self.renderer is not None:
                    self.renderer.close()
                self.model = sim.model
                self.data = mujoco.MjData(self.model)
                self.signature = mujoco.mjtState.mjSTATE_INTEGRATION
                self.integration = np.empty(mujoco.mj_stateSize(self.model, self.signature))
                self.renderer = None
                generation = self.odometry.generation
                self.odometry = IntegratedOdometry()
                self.odometry.generation = generation
                self.last = None
            mujoco.mj_getState(self.model, sim.data, self.integration, self.signature)
            epoch, stamp = int(sim.epoch), round(float(sim.data.time)*1e9)
            if self.last == (epoch, stamp):
                return None
            clock = host_clock()
            settings = dict(settings)
        mujoco.mj_setState(self.model, self.data, self.integration, self.signature)
        mujoco.mj_forward(self.model, self.data)
        body = self.model.body("pelvis").id
        lidar = self.model.site("lidar").id
        camera = self.model.camera("front").id
        rotation = self.data.xmat[body].reshape(3, 3)
        if rotation[2, 2] < np.cos(np.deg2rad(10)):
            raise ValueError("planar background mapping requires an upright body")
        velocity = np.zeros(6)
        mujoco.mj_objectVelocity(self.model, self.data, mujoco.mjtObj.mjOBJ_BODY, body, velocity, 1)
        odometry, uncertainty = self.odometry.update(epoch, stamp, velocity[3:], velocity[2])
        dropout = float(settings.get("lidar_dropout", 0.))
        if dropout != self.dropout:
            self.dropout = dropout
            self.lidar = Lidar(dropout=dropout)
        sensor = SimpleNamespace(model=self.model, data=self.data, lidar_id=lidar, epoch=epoch,
                                 wall_timestamp_ns=clock["unix_ns"], geom_group=np.array([1, 0, 0, 0, 0, 0], dtype=np.uint8))
        scan = self.lidar.sample(sensor)
        # These differences are fixed mounting extrinsics. No absolute body
        # position is passed to the mapper or odometry integrator.
        origin = rotation.T @ (self.data.site_xpos[lidar]-self.data.xpos[body])
        lidar_rotation = rotation.T @ self.data.site_xmat[lidar].reshape(3, 3)
        points = scan["xyz"] @ lidar_rotation.T + origin
        if len(points) < 40:
            raise ValueError("insufficient measured LiDAR returns")
        downward = points[points[:, 2] < -.2, 2]
        if len(downward) < 20:
            raise ValueError("floor height is not observable in this scan")
        # The dominant downward horizontal surface estimates floor height.
        bins, counts = np.unique(np.round(downward/.025).astype(int), return_counts=True)
        floor_bin = bins[counts.argmax()]
        height = -float(np.median(downward[np.abs(downward-floor_bin*.025) <= .025]))
        if self.floor_generation != self.odometry.generation:
            self.floor_generation, self.floor_height = self.odometry.generation, height
        elif abs(height-self.floor_height) > .08:
            height, uncertainty = self.floor_height, 1.
        else:
            self.floor_height = height
        clock["simulation_epoch"] = epoch
        observation = dict(points_body=points, origin_body=origin, odometry=odometry,
                           odometry_uncertainty_m=uncertainty, body_height_m=height,
                           epoch=self.odometry.generation, simulation_ns=stamp, acquisition_host=clock,
                           source="G1 simulated LiDAR and integrated body-velocity/gyro odometry",
                           calibration={"body_from_lidar": transform(origin, lidar_rotation)})
        if settings.get("camera_enabled", True):
            if self.renderer is None:
                self.renderer = mujoco.Renderer(self.model, height=90, width=160)
            self.renderer.update_scene(self.data, camera=camera)
            image = io.BytesIO()
            Image.fromarray(self.renderer.render()).save(image, format="JPEG", quality=80)
            observation["camera"] = dict(encoding="jpeg", width=160, height=90,
                intrinsics_fx_fy_cx_cy=list(intrinsics(160, 90, float(self.model.cam_fovy[camera]))),
                data_base64=base64.b64encode(image.getvalue()).decode())
            optical = self.data.cam_xmat[camera].reshape(3, 3) @ np.diag([1., -1., -1.])
            observation["calibration"]["body_from_camera_optical"] = transform(
                rotation.T @ (self.data.cam_xpos[camera]-self.data.xpos[body]), rotation.T @ optical)
        self.last = epoch, stamp
        return observation

    def close(self):
        if self.renderer is not None:
            self.renderer.close()


class RuntimeMapping:
    def __init__(self, runtime, directory):
        self.runtime, self.directory = runtime, Path(directory)
        self.result = dict(state="pending", observations=0, skipped=0, last_error=None)
        self.map_snapshot = None

    def snapshot(self):
        return {"status": copy.deepcopy(self.result), "map": copy.deepcopy(self.map_snapshot)}

    def run(self):
        mapper = recorder = None
        sampler = MeasuredSampler()
        try:
            directory = os.environ.get("WENDY_DATA_STREAM_DIR")
            socket = str(Path(directory)/"mapping.sock") if directory else None
            recorder = LiveRecorder(os.environ.get("G1_MAPPING_RECORDER"), spool_dir=self.directory/"outbox",
                store=os.environ.get("G1_MAPPING_RECORD_STORE"), socket=socket)
            mapper = BackgroundMapper(self.directory, recorder)
            while not self.runtime.stop_event.is_set():
                started = time.monotonic()
                try:
                    mapper._record_revisions()
                    observation = sampler.capture(self.runtime)
                    if observation is not None:
                        state = mapper.process(observation)
                        self.result.update(state=state["state"], room_id=state.get("room_id"),
                                           observations=state["observations"], last_error=state.get("last_error"),
                                           recording=recorder.status, storage=state.get("storage"),
                                           localization=state.get("localization"), map_pose=state.get("map_pose"))
                        if state.get("room_id"):
                            self.map_snapshot = mapper.store.snapshot(state["room_id"])
                    else:
                        self.result["skipped"] += 1
                except Exception as exc:
                    # Sampling resumes after transient recorder backpressure;
                    # rejected observations never become map evidence.
                    self.result.update(state="blocked", last_error=str(exc), recording=recorder.status,
                                       map_pose=None, localization=None)
                    self.result["skipped"] += 1
                self.result["last_cycle_seconds"] = time.monotonic()-started
                self.runtime.stop_event.wait(max(.01, .5-(time.monotonic()-started)))
        except Exception as exc:
            self.result.update(state="failed", last_error=str(exc), map_pose=None, localization=None)
        finally:
            sampler.close()
            if mapper is not None:
                try:
                    self.result["recording"] = mapper.close()
                except Exception as exc:
                    self.result.update(state="failed", last_error=str(exc))
            elif recorder is not None:
                self.result["recording"] = recorder.close()
            self.result["stopped"] = True
