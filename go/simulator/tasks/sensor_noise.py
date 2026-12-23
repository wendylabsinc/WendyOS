"""Seeded sensor imperfections applied to the public simulation ROS stream."""

import io
import math
import threading
from array import array

import numpy as np
from PIL import Image, ImageFilter
from room_lidar import ELEVATIONS_DEGREES, HORIZONTAL_RING

PROFILES = ("baseline", "mild", "moderate")
# Match the declared room LiDAR pattern for coherent scan/cloud perturbations.
ELEVATIONS_DEG = np.array(ELEVATIONS_DEGREES)
AZIMUTHS = 360


def timestamp(message):
    stamp = message.header.stamp
    return stamp.sec + stamp.nanosec / 1e9


class SensorNoise:
    def __init__(self, profile="mild", seed=0):
        if profile not in PROFILES:
            raise ValueError("Unknown sensor noise profile")
        if type(seed) is not int or not 0 <= seed <= 2**31 - 1:
            raise ValueError("Noise seed must be an integer from 0 to 2147483647")
        self.profile = profile
        self.lock = threading.Lock()
        streams = np.random.SeedSequence(seed).spawn(4)
        params = np.random.default_rng(streams[0])
        self.lidar_rng = np.random.default_rng(streams[1])
        self.odom_rng = np.random.default_rng(streams[2])
        self.image_rng = np.random.default_rng(streams[3])
        strength = {"baseline": 0, "mild": 1, "moderate": 4}[profile]
        self.manifest = {
            "model": "wendy.simulation-sensor-noise.v1",
            "profile": profile,
            "seed": seed,
            "lidar_range_std_m": float(params.uniform(0.006, 0.014) * strength),
            "lidar_range_scale_bias": float(params.uniform(-0.002, 0.002) * strength),
            "lidar_dropout_probability": float(params.uniform(0.002, 0.01) * strength),
            "odom_distance_scale_bias": float(params.uniform(-0.003, 0.003) * strength),
            "odom_drift_xy_mps": (params.normal(0, 0.0002, 2) * strength).tolist(),
            "odom_yaw_drift_radps": float(
                params.normal(0, math.radians(0.01)) * strength
            ),
            "odom_walk_xy_m_per_sqrt_s": 0.0002 * strength,
            "odom_walk_yaw_rad_per_sqrt_s": math.radians(0.003) * strength,
            "camera_exposure_gain": float(1 + params.uniform(-0.05, 0.05) * strength),
            "camera_black_offset_levels": float(params.uniform(-2, 2) * strength),
            "camera_pixel_std_levels": float(params.uniform(0.5, 1.5) * strength),
            "camera_blur_radius_px": float(params.uniform(0.1, 0.3) * strength),
        }
        self.lidar_stamp = None
        self.lidar_error = self.lidar_keep = None
        self.odom_origin = None
        self.odom_stamp = None
        self.odom_drift = np.zeros(3)
        self.odom_covariance = None
        self.camera_jpeg = None

    def apply(self, topic, message, *, cloud_trace=None):
        """Modify a freshly populated message, leaving simulator state untouched."""
        if self.profile == "baseline":
            if cloud_trace is not None and topic == "/utlidar/cloud":
                from episode_trace import cloud_points
                points = cloud_points(message)
                cloud_trace(points, points, np.arange(len(points)))
            return
        handler = {
            "/scan": self.scan,
            "/utlidar/cloud": self.cloud,
            "/odom": self.odometry,
            "/camera/color/image_raw": self.camera,
        }.get(topic)
        if handler is not None:
            with self.lock:
                if topic == "/utlidar/cloud":
                    handler(message, cloud_trace=cloud_trace)
                else:
                    handler(message)

    def lidar_sample(self, message):
        stamp = timestamp(message)
        if self.lidar_stamp != stamp:
            shape = (len(ELEVATIONS_DEG), AZIMUTHS)
            self.lidar_error = self.lidar_rng.normal(
                0, self.manifest["lidar_range_std_m"], shape
            )
            self.lidar_keep = (
                self.lidar_rng.random(shape)
                >= self.manifest["lidar_dropout_probability"]
            )
            self.lidar_stamp = stamp
        return self.lidar_error, self.lidar_keep

    def scan(self, message):
        error, keep = self.lidar_sample(message)
        values = np.asarray(message.ranges, dtype=np.float64)
        angles = message.angle_min + np.arange(len(values)) * message.angle_increment
        columns = (
            np.rint((angles + math.pi) * AZIMUTHS / math.tau).astype(int) % AZIMUTHS
        )
        measured = (
            values * (1 + self.manifest["lidar_range_scale_bias"])
            + error[HORIZONTAL_RING, columns]
        )
        valid = (
            np.isfinite(values)
            & keep[HORIZONTAL_RING, columns]
            & (measured >= message.range_min)
            & (measured <= message.range_max)
        )
        message.ranges = np.where(valid, measured, np.inf).astype(np.float32).tolist()

    def cloud(self, message, *, cloud_trace=None):
        error, keep = self.lidar_sample(message)
        fields = {field.name: field.offset for field in message.fields}
        if message.height != 1 or message.is_bigendian:
            raise ValueError("Expected the simulation's little-endian flat point cloud")
        dtype = np.dtype(
            {
                "names": ["x", "y", "z"],
                "formats": ["<f4"] * 3,
                "offsets": [fields[name] for name in ("x", "y", "z")],
                "itemsize": message.point_step,
            }
        )
        data = np.frombuffer(message.data, dtype=dtype, count=message.width).copy()
        points = np.column_stack([data[name] for name in ("x", "y", "z")])
        ranges = np.linalg.norm(points, axis=1)
        valid = np.isfinite(points).all(axis=1) & (ranges > 0)
        # Recover each emitted ray's index so the horizontal scan and cloud
        # retain exactly the same range error and missing returns.
        angles = np.arctan2(points[:, 1], points[:, 0])
        columns = (
            np.rint((angles + math.pi) * AZIMUTHS / math.tau).astype(int) % AZIMUTHS
        )
        elevations = np.degrees(
            np.arctan2(points[:, 2], np.linalg.norm(points[:, :2], axis=1))
        )
        rings = np.abs(elevations[:, None] - ELEVATIONS_DEG).argmin(axis=1)
        measured = (
            ranges * (1 + self.manifest["lidar_range_scale_bias"])
            + error[rings, columns]
        )
        valid &= keep[rings, columns] & (measured >= 0.10) & (measured <= 12.0)
        data = data[valid]
        for axis, name in enumerate(("x", "y", "z")):
            data[name] = points[valid, axis] * measured[valid] / ranges[valid]
        message.data = array("B", data.tobytes())
        message.width = len(data)
        message.row_step = len(data) * message.point_step
        message.is_dense = True
        if cloud_trace is not None:
            cloud_trace(points, np.column_stack([data[name] for name in ("x", "y", "z")]), np.flatnonzero(valid))

    def odometry(self, message):
        now = timestamp(message)
        position = message.pose.pose.position
        xy = np.array([position.x, position.y])
        if self.odom_origin is None:
            self.odom_origin = xy.copy()
            self.odom_stamp = now
            self.odom_covariance = list(message.pose.covariance)
        dt = max(0.0, now - self.odom_stamp)
        self.odom_stamp = now
        rates = np.r_[
            self.manifest["odom_drift_xy_mps"], self.manifest["odom_yaw_drift_radps"]
        ]
        walk = np.array(
            [self.manifest["odom_walk_xy_m_per_sqrt_s"]] * 2
            + [self.manifest["odom_walk_yaw_rad_per_sqrt_s"]]
        )
        self.odom_drift += rates * dt + self.odom_rng.normal(size=3) * walk * math.sqrt(
            dt
        )
        scale = 1 + self.manifest["odom_distance_scale_bias"]
        measured = (
            self.odom_origin + (xy - self.odom_origin) * scale + self.odom_drift[:2]
        )
        position.x, position.y = map(float, measured)
        quaternion = message.pose.pose.orientation
        w, x, y, z = quaternion.w, quaternion.x, quaternion.y, quaternion.z
        c, s = math.cos(self.odom_drift[2] / 2), math.sin(self.odom_drift[2] / 2)
        quaternion.w = c * w - s * z
        quaternion.x = c * x - s * y
        quaternion.y = c * y + s * x
        quaternion.z = c * z + s * w
        yaw = math.atan2(2 * (w * z + x * y), 1 - 2 * (y * y + z * z))
        velocity = message.twist.twist.linear
        velocity.x = (
            velocity.x * scale + math.cos(yaw) * rates[0] + math.sin(yaw) * rates[1]
        )
        velocity.y = (
            velocity.y * scale - math.sin(yaw) * rates[0] + math.cos(yaw) * rates[1]
        )
        message.twist.twist.angular.z += float(rates[2])
        # The upstream publisher reuses this message. Derive covariance from
        # its original values each time instead of repeatedly adding noise.
        covariance = self.odom_covariance.copy()
        for index, drift in zip((0, 7, 35), self.odom_drift):
            covariance[index] += float(drift * drift)
        message.pose.covariance = covariance

    def camera(self, message):
        if message.encoding != "rgb8":
            raise ValueError("Expected the simulation's RGB camera stream")
        pixels = np.ndarray(
            (message.height, message.width, 3),
            dtype=np.uint8,
            buffer=message.data,
            strides=(message.step, 3, 1),
        )
        image = Image.fromarray(pixels).filter(
            ImageFilter.GaussianBlur(self.manifest["camera_blur_radius_px"])
        )
        measured = np.asarray(image).astype(np.float32)
        measured *= self.manifest["camera_exposure_gain"]
        measured += self.manifest["camera_black_offset_levels"]
        measured += self.image_rng.normal(
            0,
            self.manifest["camera_pixel_std_levels"],
            (message.height, message.width, 1),
        ).astype(np.float32)
        message.data = array("B", measured.clip(0, 255).astype(np.uint8).tobytes())
        message.step = message.width * 3
        preview = io.BytesIO()
        Image.frombytes(
            "RGB", (message.width, message.height), bytes(message.data)
        ).save(preview, format="JPEG", quality=82)
        self.camera_jpeg = preview.getvalue()


class NoisyPublisher:
    """Apply the currently selected episode profile before ROS serialization."""

    def __init__(self, publisher, runtime, topic, trace_context=None):
        self.publisher = publisher
        self.runtime = runtime
        self.topic = topic
        self.trace_context = trace_context
        self.odom_covariance = None

    def publish(self, message):
        if self.topic == "/odom":
            if self.odom_covariance is None:
                self.odom_covariance = list(message.pose.covariance)
            message.pose.covariance = self.odom_covariance.copy()
        noise = getattr(self.runtime, "sensor_noise", None)
        trace = getattr(self.runtime, "trajectory_trace", None)
        capture = None
        if trace is not None and trace.capture_clouds and self.topic == "/utlidar/cloud" and self.trace_context is not None:
            metadata = dict(self.trace_context(), capture_wall_unix_ns=message.header.stamp.sec*10**9+message.header.stamp.nanosec,
                            frame=message.header.frame_id)
            def capture(clean, noisy, indices):
                try:
                    trace.cloud_pair(clean, noisy, indices, metadata)
                except Exception as exc:
                    trace.note_error("cloud capture: " + str(exc))
        if noise is not None:
            if capture is None:
                noise.apply(self.topic, message)
            else:
                noise.apply(self.topic, message, cloud_trace=capture)
        self.publisher.publish(message)

    def __getattr__(self, name):
        return getattr(self.publisher, name)
