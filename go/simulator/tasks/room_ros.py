"""Publish the simulation's articulated joints and loose-object ground truth."""

import json
import math
import time
from array import array

import mujoco
import numpy as np
from robot_profile import module
ros, slow_sensors = module("ros"), module("slow_sensors")
SlowObservations, timestamp = slow_sensors.SlowObservations, slow_sensors.timestamp
from geometry_msgs.msg import PoseStamped, TransformStamped
from room_lidar import RoomLidar
from sensor_msgs.msg import CameraInfo, Image
from sensor_noise import NoisyPublisher
from std_msgs.msg import Bool, String
from trajectory_msgs.msg import JointTrajectory


class RoomObservations(ros.RobotObservations):
    def __init__(self, runtime):
        super().__init__(runtime)
        self.odom_pub = NoisyPublisher(self.odom_pub, runtime, "/odom")
        self.joint.name = runtime.sim.joint_names + runtime.sim.fingers
        self.loc_report = self.create_publisher(
            String, "/simulation/localization/status", 5
        )
        self.loc_pose = self.create_publisher(
            PoseStamped, "/simulation/localization/estimate", 5
        )
        self.last_loc_stamp = 0
        self.create_subscription(
            JointTrajectory,
            "/simulation/dex3/joint_trajectory",
            self.receive_targets,
            1,
        )

    def receive_targets(self, msg):
        with self.runtime.lock:
            sim = self.runtime.sim
            r = sim.reach
            if (
                not r
                or not r["external"]
                or sim.owner != r["token"]
                or msg.header.frame_id != r.get("episode")
                or len(msg.points) != 1
                or list(msg.joint_names) != sim.right_names
            ):
                return
            timestamp = msg.header.stamp.sec + msg.header.stamp.nanosec / 1e9
            if not 0 <= time.time() - timestamp <= 0.5:
                return
            values = np.asarray(msg.points[0].positions)
            bounds = sim.model.jnt_range[
                [sim.model.joint(n).id for n in sim.right_names]
            ]
            if (
                values.shape != (14,)
                or not np.isfinite(values).all()
                or np.any(values < bounds[:, 0])
                or np.any(values > bounds[:, 1])
            ):
                return
            r["external_target"] = values.copy()
            r["external_time"] = time.monotonic()

    def publish_motion(self, state, stamp, body_velocity):
        update = getattr(self.runtime, "localization_result", None)
        if update and update[0] != self.last_loc_stamp:
            ns, report = update
            self.last_loc_stamp = ns
            self.loc_report.publish(String(data=json.dumps(report, allow_nan=False)))
            if "estimate" in report and report.get("epoch") == state["epoch"]:
                x, y, yaw = report["estimate"]
                pose = PoseStamped()
                pose.header.frame_id = "simulation_world"
                pose.header.stamp = timestamp(ns)
                pose.pose.position.x = x
                pose.pose.position.y = y
                pose.pose.orientation.w = math.cos(yaw / 2)
                pose.pose.orientation.z = math.sin(yaw / 2)
                self.loc_pose.publish(pose)
        sim, d = self.sampler.sim, self.sampler.data
        combined = dict(state)
        for key, fingers in (
            ("joint_position", d.qpos[sim.hand_q]),
            ("joint_velocity", d.qvel[sim.hand_v]),
            ("joint_effort", d.qfrc_actuator[sim.hand_v]),
        ):
            combined[key] = np.concatenate((state[key], fingers))
        super().publish_motion(combined, stamp, body_velocity)
        trace = getattr(self.runtime, "trajectory_trace", None)
        if trace is not None and trace.epoch == state["epoch"]:
            try:
                from episode_trace import physics_sample
                trace.record("physics", sample_epoch=state["epoch"], **physics_sample(self.sampler, state, self.odom))
            except Exception as exc:
                trace.note_error("physics sample: " + str(exc))
        transforms = []
        for slot, item_id in sim.item_ids.copy().items():
            b = sim.model.body(f"loose_{slot}").id
            tf = TransformStamped()
            tf.header.stamp = stamp
            tf.header.frame_id = "simulation_world"
            tf.child_frame_id = "item_" + item_id
            ros.vector(tf.transform.translation, d.xpos[b])
            ros.quaternion(tf.transform.rotation, d.xquat[b])
            transforms.append(tf)
        if transforms:
            self.tf.sendTransform(transforms)


class RoomCamera(SlowObservations):
    """Render depth and the can mask on demand from the live head camera."""

    def __init__(self, runtime, samples):
        super().__init__(runtime, samples)
        self.scan_pub = NoisyPublisher(self.scan_pub, runtime, "/scan")
        self.cloud_pub = NoisyPublisher(self.cloud_pub, runtime, "/utlidar/cloud",
            trace_context=lambda: dict(epoch=self.sampler.epoch, sim_time_s=float(self.sampler.data.time),
                lidar_position_world=self.sampler.data.site_xpos[self.sampler.lidar_id].tolist(),
                lidar_rotation_world=self.sampler.data.site_xmat[self.sampler.lidar_id].reshape(3,3).tolist()))
        self.image_pub = NoisyPublisher(
            self.image_pub, runtime, "/camera/color/image_raw"
        )
        self.depth_pub = self.create_publisher(Image, "/camera/depth/image_rect_raw", 1)
        self.mask_pub = self.create_publisher(Image, "/perception/can_mask", 1)
        self.visible_pub = self.create_publisher(Bool, "/perception/can_visible", 1)
        self.depth_info = self.create_publisher(
            CameraInfo, "/camera/depth/camera_info", 1
        )
        self.renderer = self.depth_model = None
        self.last_depth = 0.0

    def sample(self):
        super().sample()
        now = time.monotonic()
        if now - self.last_depth < 0.15:
            return
        need_depth = (
            self.depth_pub.get_subscription_count()
            or self.depth_info.get_subscription_count()
        )
        need_mask = (
            self.mask_pub.get_subscription_count()
            or self.visible_pub.get_subscription_count()
        )
        if not (need_depth or need_mask):
            return
        self.last_depth = now
        with self.runtime.lock:
            sim = self.runtime.sim
            if (
                sim.mode in ("paused", "fault")
                or not self.runtime.sensor_settings["camera_enabled"]
            ):
                return
            model = sim.model
            qpos = sim.data.qpos.copy()
            epoch, generation = sim.epoch, self.runtime.observation_generation
            gids = [model.geom(f"can_{slot}").id for slot in sim.item_ids]
            gids.extend(model.geom(f"lid_{slot}").id for slot in sim.item_ids)
            stamp = timestamp(time.time_ns())
        if self.depth_model is not model:
            if self.renderer:
                self.renderer.close()
            self.renderer = mujoco.Renderer(model, height=360, width=640)
            self.depth_data = mujoco.MjData(model)
            self.depth_model = model
        self.depth_data.qpos[:] = qpos
        mujoco.mj_forward(model, self.depth_data)
        opts = mujoco.MjvOption()
        opts.geomgroup[3] = 0
        out = []
        if need_depth:
            self.renderer.enable_depth_rendering()
            self.renderer.update_scene(
                self.depth_data, camera="front", scene_option=opts
            )
            depth = np.ascontiguousarray(self.renderer.render(), dtype="<f4")
            out.append((self.depth_pub, "32FC1", depth))
            self.renderer.disable_depth_rendering()
        if need_mask:
            self.renderer.enable_segmentation_rendering()
            self.renderer.update_scene(
                self.depth_data, camera="front", scene_option=opts
            )
            ids = self.renderer.render()
            mask = (
                (ids[:, :, 1] == int(mujoco.mjtObj.mjOBJ_GEOM))
                & np.isin(ids[:, :, 0], gids)
            ).astype(np.uint8) * 255
            out.append((self.mask_pub, "mono8", mask))
            self.renderer.disable_segmentation_rendering()
        with self.runtime.observation_lock:
            if not self.current(epoch, generation):
                return
            for pub, encoding, pixels in out:
                image = Image()
                image.header.frame_id = self.image.header.frame_id
                image.header.stamp = stamp
                image.height, image.width = pixels.shape
                image.encoding = encoding
                image.step = pixels.strides[0]
                image.data = array("B", pixels.tobytes())
                pub.publish(image)
            if need_depth:
                self.info.header.stamp = stamp
                self.depth_info.publish(self.info)
            if need_mask:
                self.visible_pub.publish(Bool(data=bool(mask.any())))


def use_room_observations():
    slow_sensors.Lidar = RoomLidar
    ros.RobotObservations = RoomObservations
    ros.SlowObservations = RoomCamera
