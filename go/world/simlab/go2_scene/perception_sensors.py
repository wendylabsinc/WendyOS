"""Simulated Go2 odometry and noisy LiDAR samples, in the physics clock."""

from contextlib import nullcontext
from types import SimpleNamespace

import mujoco
import numpy as np

from survey import PhysicsSampler, lidar, odometry_step, range_sweep, yaw_matrix


SCHEMA = "wendy.simlab.go2-perception-sensors.v1"


def transform(rotation, translation):
    result = np.eye(4)
    result[:3, :3] = rotation
    result[:3, 3] = translation
    return result


def mount_rotation(quaternion):
    matrix = np.empty(9)
    mujoco.mju_quat2Mat(matrix, quaternion)
    return matrix.reshape(3, 3)


class RobotSensors:
    """Velocity, gyro and gravity sensor emulator with a separate odometry integrator."""

    def __init__(self, sim, seed):
        if seed < 0:
            raise ValueError("sensor seed must be nonnegative")
        self.seed = seed
        self.sampler = PhysicsSampler(sim)
        self.runtime = SimpleNamespace(lock=nullcontext(), sim=sim)
        self.pose_rng, self.lidar_rng = (
            np.random.default_rng(s) for s in np.random.SeedSequence(seed).spawn(2)
        )
        self.pose_stride = round(.02 / sim.model.opt.timestep)
        self.scan_stride = round(.2 / sim.model.opt.timestep)
        self.pose_time, self.pose, self.scan_time, self.sweeps = [], [], [], []
        self.velocities, self.gyros, self.up_vectors = [], [], []
        self.estimate = np.zeros(3)
        self.height = 0.

        # The room and Simulation.reset specify this surveyed starting datum.
        # Position and heading after reset must come from the sensor samples.
        self.world_from_odom = transform(np.eye(3), [0., 0., .34])
        model = sim.model
        lidar_id = self.sampler.lidar_id
        camera = model.camera("go2_front").id
        if model.site_bodyid[lidar_id] != sim.body_id or model.cam_bodyid[camera] != sim.body_id:
            raise ValueError("Go2 sensors must be rigidly mounted on the base")
        self.base_from_lidar = transform(mount_rotation(model.site_quat[lidar_id]), model.site_pos[lidar_id])
        optical = np.diag([1., -1., -1.])
        self.base_from_camera = transform(mount_rotation(model.cam_quat[camera]) @ optical, model.cam_pos[camera])
        fixed = model.camera("ip_camera").id
        if model.body_weldid[model.cam_bodyid[fixed]] != 0:
            raise ValueError("the surveyed IP camera must be fixed in the room")
        self.world_from_fixed_camera = transform(sim.data.cam_xmat[fixed].reshape(3, 3) @ optical,
                                                 sim.data.cam_xpos[fixed])

    def sample(self, tick):
        if tick % self.pose_stride:
            return
        if not self.sampler.capture(self.runtime):
            raise RuntimeError("Go2 sensor acquisition failed")
        data = self.sampler.data
        rotation = data.xmat[self.sampler.sim.body_id].reshape(3, 3)

        # Only the sensor emulator reads the simulated rigid body orientation.
        # The estimator receives a noisy normalized gravity direction in the
        # body frame, velocity in body axes and the gyro rate, with no room yaw.
        up = rotation[2, :] + self.pose_rng.normal(0, .004, 3)
        up /= np.linalg.norm(up)
        velocity = rotation.T @ data.qvel[:3] + self.pose_rng.normal(0, .01, 3)
        gyro = data.qvel[3:6] + self.pose_rng.normal(0, .008, 3)
        roll = np.arctan2(up[1], up[2])
        pitch = np.arctan2(-up[0], np.hypot(up[1], up[2]))
        cr, sr = np.cos(roll), np.sin(roll)
        cp, sp = np.cos(pitch), np.sin(pitch)
        tilt = np.array([[cp, sp * sr, sp * cr], [0., cr, -sr], [-sp, cp * sr, cp * cr]])
        at = float(data.time)
        if self.pose_time:
            dt = at - self.pose_time[-1]
            local_delta = (tilt @ velocity) * dt
            self.height += local_delta[2]
            yaw_delta = (sr * gyro[1] + cr * gyro[2]) / cp * dt
            # The survey bias model consumes a body-relative translation and yaw increment.
            self.estimate = odometry_step(np.zeros(3), np.r_[local_delta[:2], yaw_delta], self.estimate)
        self.pose.append(transform(yaw_matrix(self.estimate[2]) @ tilt, [*self.estimate[:2], self.height]))
        self.pose_time.append(at)
        self.velocities.append(velocity)
        self.gyros.append(gyro)
        self.up_vectors.append(up)
        if tick % self.scan_stride == 0:
            orientation = data.site_xmat[self.sampler.lidar_id].reshape(3, 3)
            self.sweeps.append(range_sweep(self.sampler, orientation, self.lidar_rng))
            self.scan_time.append(at)

    def write(self, path):
        np.savez_compressed(
            path, schema=SCHEMA, seed=self.seed, pose_time_s=self.pose_time, odom_from_base=self.pose,
            body_velocity_mps=self.velocities, body_angular_velocity_radps=self.gyros, body_up_unit=self.up_vectors,
            lidar_time_s=self.scan_time, lidar_ranges_m=self.sweeps, lidar_directions=lidar.DIRECTIONS.astype(np.float32),
            world_from_odom=self.world_from_odom, base_from_lidar=self.base_from_lidar,
            base_from_camera=self.base_from_camera, world_from_fixed_camera=self.world_from_fixed_camera,
        )
