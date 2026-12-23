"""Translate simulated ROS observations into the standard demo sensor contract."""

import math
import time
from collections import deque
from types import SimpleNamespace

import numpy as np
from robot_profile import ROBOT, module
LIDAR_POSITION = module("sensors").LIDAR_POSITION
LIDAR_FRAME = "utlidar_lidar" if ROBOT == "go2" else "lidar_link"
from go2_localization import rotation
from nav_msgs.msg import Odometry
from rclpy.executors import SingleThreadedExecutor
from rclpy.node import Node
from rclpy.qos import qos_profile_sensor_data
from sensor_msgs.msg import LaserScan, PointCloud2


def stamp(msg):
    return msg.header.stamp.sec + msg.header.stamp.nanosec / 1e9


def quaternion_matrix(q):
    x, y, z, w = q.x, q.y, q.z, q.w
    return np.array(
        [
            [1 - 2 * (y * y + z * z), 2 * (x * y - z * w), 2 * (x * z + y * w)],
            [2 * (x * y + z * w), 1 - 2 * (x * x + z * z), 2 * (y * z - x * w)],
            [2 * (x * z - y * w), 2 * (y * z + x * w), 1 - 2 * (x * x + y * y)],
        ]
    )


class EpisodeSensors(Node):
    def __init__(self, episode, begin, localizer=None, config=None, *, stream_odometry=False):
        super().__init__("twin_localize_" + episode)
        self.begin = begin
        self.episode = episode
        self.localizer = localizer
        self.origin = None
        self.odom = deque(maxlen=200)
        self.stream_odometry = stream_odometry
        self.pose_updates = deque()
        self.trace_odometry = deque(maxlen=200)
        self.latest = None
        self.scan = None
        from observation_diagnostics import ObservationDiagnostics
        self.diagnostics = ObservationDiagnostics(episode, (config or {}).get("record_observations", False))
        self.frames = 0
        self.travel = 0.0
        self.odom_samples = 0
        self.odom_started_at = None
        self.yaw_change = 0.0
        self.yaw_travel = 0.0
        self.max_yaw_excursion = 0.0
        self.max_displacement = 0.0
        from transport_faults import DelayQueue, validate
        faults = validate((config or {}).get("transport", {}))
        self.transport_queues = []
        for typ, topic, callback in [
            (Odometry, "/odom", self.on_odom),
            (LaserScan, "/scan", self.on_scan),
            (PointCloud2, "/utlidar/cloud", self.on_cloud),
        ]:
            queue = DelayQueue(faults["sensor_latency_ms"], faults["sensor_jitter_ms"],
                               faults["sensor_loss"], (config or {}).get("seed", 0) + len(self.transport_queues))
            self.transport_queues.append(queue)
            self.create_subscription(typ, topic, lambda msg, q=queue, cb=callback: q.submit(cb, msg), qos_profile_sensor_data)
        self.executor_loop = SingleThreadedExecutor()
        self.executor_loop.add_node(self)

    def spin(self):
        for _ in range(12):
            self.executor_loop.spin_once(timeout_sec=0.0)
        for queue in self.transport_queues:
            queue.flush()

    def close(self):
        self.diagnostics.save()
        self.executor_loop.shutdown()
        self.destroy_node()

    def on_odom(self, msg):
        t = stamp(msg)
        if t < self.begin:
            return
        p = msg.pose.pose.position
        attitude = quaternion_matrix(msg.pose.pose.orientation)
        yaw = math.atan2(attitude[1, 0], attitude[0, 0])
        xy = np.array([p.x, p.y])
        if self.origin is None:
            self.origin = (xy, yaw)
        local = (xy - self.origin[0]) @ rotation(self.origin[1])
        pose = np.r_[local, math.remainder(yaw - self.origin[1], math.tau)]
        if self.odom:
            self.travel += float(np.linalg.norm(pose[:2] - self.odom[-1][1][:2]))
            turn = math.remainder(float(pose[2] - self.odom[-1][1][2]), math.tau)
            self.yaw_change += turn
            self.yaw_travel += abs(turn)
        if self.odom_started_at is None:
            self.odom_started_at = t
        self.odom_samples += 1
        self.max_yaw_excursion = max(self.max_yaw_excursion, abs(self.yaw_change))
        self.max_displacement = max(self.max_displacement, float(np.linalg.norm(pose[:2])))
        rebase = np.eye(3)
        rebase[:2, :2] = rotation(-self.origin[1])
        v = msg.twist.twist
        neutral = math.hypot(v.linear.x, v.linear.y) < 0.04 and abs(v.angular.z) < 0.06
        self.odom.append((t, pose, rebase @ attitude, p.z, neutral))
        if self.stream_odometry:
            if len(self.pose_updates) >= 128:
                raise RuntimeError("Native odometry queue overflowed; localization stopped")
            self.pose_updates.append(dict(odom=pose.tolist(), stamp=t, height=float(p.z),
                                          up=float(attitude[2, 2]), neutral=bool(neutral)))
        from episode_trace import odometry_message
        self.trace_odometry.append(dict(ros_odometry=odometry_message(msg), rebased_pose=pose.tolist(),
                                       rebase_anchor_xy=self.origin[0].tolist(), rebase_anchor_yaw=self.origin[1],
                                       received_wall_unix_ns=time.time_ns(), received_monotonic_ns=time.monotonic_ns()))

    def on_cloud(self, msg):
        t = stamp(msg)
        if t < self.begin:
            self.diagnostics.reject("before_episode")
            return
        if not self.odom:
            self.diagnostics.reject("missing_odometry")
            return
        if msg.header.frame_id != LIDAR_FRAME:
            self.diagnostics.reject("wrong_frame")
            return
        sample = min(self.odom, key=lambda row: abs(t - row[0]))
        age, skew = time.time() - t, abs(sample[0] - t)
        if not 0 <= age < 0.5:
            self.diagnostics.reject("stale_cloud", cloud_age_s=age, pose_cloud_skew_s=skew)
            return
        if skew > 0.15:
            self.diagnostics.reject("pose_cloud_skew", cloud_age_s=age, pose_cloud_skew_s=skew)
            return
        fields = {f.name: f for f in msg.fields}
        if (
            msg.is_bigendian
            or msg.height != 1
            or any(n not in fields or fields[n].datatype != 7 for n in ("x", "y", "z"))
        ):
            return
        data = np.ndarray(
            (msg.width,),
            dtype=np.dtype(
                {
                    "names": ["x", "y", "z"],
                    "formats": ["<f4"] * 3,
                    "offsets": [fields[n].offset for n in ("x", "y", "z")],
                    "itemsize": msg.point_step,
                }
            ),
            buffer=msg.data,
        )
        points = np.column_stack([data[n] for n in ("x", "y", "z")])
        points = points[np.isfinite(points).all(axis=1)]
        _, pose, attitude, height, neutral = sample
        # ROS odometry supplies height and attitude. Only XY and yaw are rebased.
        points = (points + LIDAR_POSITION) @ attitude.T + [*pose[:2], height]
        self.frames += 1
        self.latest = {
            "points": points,
            "odom": pose.tolist(),
            "stamp": t,
            "height": float(height),
            "up": float(attitude[2, 2]),
            "neutral": bool(neutral),
            "trace_observation": dict(cloud_capture_wall_unix_s=t,
                pose_cloud_skew_s=abs(sample[0]-t), cloud_frame=msg.header.frame_id,
                **min(self.trace_odometry, key=lambda item: abs(item["ros_odometry"]["capture_wall_unix_ns"]/1e9 - sample[0]))),
        }
        self.diagnostics.accept(self.latest, age, skew)
        if self.localizer is None:
            return
        self.localizer.add_state(
            {
                "x": float(pose[0]),
                "y": float(pose[1]),
                "yaw": float(pose[2]),
                "frames": self.frames,
                "odom_epoch": self.episode,
                "lidar_age_s": time.time() - t,
                "calibrated": True,
                "mode": "idle" if neutral else "moving",
                "robot": {
                    "controller_neutral": neutral,
                    "upright": bool(attitude[2, 2] > 0.9),
                },
            }
        )
        wire = np.column_stack([points, points[:, 2]]).astype("<f4")
        self.localizer.add_scan(
            SimpleNamespace(
                frame_id="odom",
                point_stride=16,
                data=wire.tobytes(),
                fields=[
                    SimpleNamespace(name=n, offset=i * 4, type=7)
                    for i, n in enumerate(("x", "y", "z", "height"))
                ],
            )
        )

    def on_scan(self, message):
        if stamp(message) >= self.begin:
            self.scan = message

    def clearance(self, direction, width=0.45):
        if self.scan is None or not 0 <= time.time() - stamp(self.scan) <= 0.5:
            return 0.0
        ranges = np.asarray(self.scan.ranges)
        angles = (
            self.scan.angle_min + np.arange(len(ranges)) * self.scan.angle_increment
        )
        sector = np.abs(np.angle(np.exp(1j * (angles - direction)))) < width
        valid = ranges[sector & np.isfinite(ranges)]
        return float(valid.min()) if valid.size >= max(3, sector.sum() * 0.45) else 0.0

    def body_clearance(self, direction, width=.45):
        if self.scan is None or not 0 <= time.time()-stamp(self.scan) <= .5:
            return 0.
        from navigation_control import scan_clearance
        return scan_clearance(self.scan.ranges, self.scan.angle_min,
                              self.scan.angle_increment, LIDAR_POSITION, direction, width)

    def observation(self):
        return self.latest

    def odometry_observations(self):
        """Every received ROS pose, in order and in the cloud's frame.

        Preserve its capture timestamp. A faster control stream must not make
        an old pose look fresh or use the simulator's hidden starting pose.
        """
        pending = list(self.pose_updates)
        self.pose_updates.clear()
        return pending

    def odometry_report(self):
        """Measured episode motion for scoring; never an estimator input or command."""
        if not self.odom:
            return None
        captured, pose, attitude, height, _ = self.odom[-1]
        return {
            "source": "ROS /odom, rebased to the first episode observation",
            "includes_sensor_noise": True,
            "first_captured_unix_s": self.odom_started_at,
            "captured_unix_s": captured,
            "samples": self.odom_samples,
            "pose": pose.tolist(),
            "height_m": float(height),
            "up": float(attitude[2, 2]),
            "translation_path_m": self.travel,
            "translation_displacement_m": float(np.linalg.norm(pose[:2])),
            "max_translation_displacement_m": self.max_displacement,
            "yaw_change_rad": self.yaw_change,
            "yaw_path_rad": self.yaw_travel,
            "max_yaw_excursion_rad": self.max_yaw_excursion,
        }
