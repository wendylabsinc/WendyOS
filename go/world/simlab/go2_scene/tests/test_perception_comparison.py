import hashlib
import json
import tempfile
import unittest
from pathlib import Path

import numpy as np
from PIL import Image

from go.world.simlab.go2_scene.perception_comparison import MODES, SCHEMA, replay_trials
from go.world.simlab.go2_scene.perception_geometry import SensorGeometry, interpolate_pose, rasterize
from go.world.simlab.go2_scene.perception_observations import Frame, observe


K = {"width": 15, "height": 15, "fx": 10., "fy": 10., "cx": 7., "cy": 7.}


def sensors():
    # A stationary plane lies three metres in front of the first robot pose.
    # The robot translates 30 cm before the RGB exposure at t=.15.
    times = np.array([0., .1, .2])
    poses = np.repeat(np.eye(4)[None], len(times), axis=0)
    poses[:, 0, 3] = 2*times
    points = np.array([[x, y, 3] for x in (-.3, 0., .3) for y in (-.3, 0., .3)])
    ranges = np.linalg.norm(points, axis=1)
    return dict(schema=SCHEMA, pose_time_s=times, odom_from_base=poses, lidar_time_s=np.array([0.]),
                lidar_ranges_m=ranges[None], lidar_directions=points/ranges[:, None], world_from_odom=np.eye(4),
                world_from_fixed_camera=np.eye(4), base_from_camera=np.eye(4), base_from_lidar=np.eye(4))


class PoseAndRangeTest(unittest.TestCase):
    def test_shortest_arc_full_orientation_and_translation(self):
        first, last = np.eye(4), np.eye(4)
        axis = np.array([1., 2., 3.]) / np.sqrt(14.)
        last[:3, :3] = 2 * np.outer(axis, axis) - np.eye(3)
        last[:3, 3] = [1, 2, 3]
        half = interpolate_pose(first, last, .5)
        np.testing.assert_allclose(half[:3, 3], [.5, 1, 1.5])
        np.testing.assert_allclose(half[:3, :3] @ half[:3, :3], last[:3, :3], atol=1e-12)
        np.testing.assert_allclose(half[:3, :3] @ axis, axis, atol=1e-12)

    def test_uses_lidar_pose_at_scan_and_camera_pose_at_exposure(self):
        sensor = SensorGeometry(sensors())
        camera = sensor.camera_at("go2_front", .15)
        self.assertAlmostEqual(camera[0, 3], .3)
        depth, info = sensor.lidar_depth(.15, camera, K)
        self.assertEqual(info["scan_time_s"], 0)
        self.assertAlmostEqual(info["scan_age_s"], .15)
        rows, cols = np.nonzero(depth)
        np.testing.assert_array_equal(np.unique(cols), [5, 6, 7])
        np.testing.assert_array_equal(np.unique(rows), [6, 7, 8])
        self.assertEqual(np.count_nonzero(depth), 9)
        fixed = sensor.camera_at("ip_camera", .15)
        fixed_depth, _ = sensor.lidar_depth(.15, fixed, K)
        np.testing.assert_array_equal(np.unique(np.nonzero(fixed_depth)[1]), [6, 7, 8])

    def test_z_buffer_keeps_nearest_observed_ray(self):
        depth = rasterize(np.array([[0., 0., 3.], [0., 0., 1.], [0., 0., -1.],
                                    [100., 0., 1.], [np.nan, 0., 1.]]), K)
        self.assertEqual(depth[7, 7], 1.)
        self.assertEqual(np.count_nonzero(depth), 1)

    def test_dropout_and_staleness_yield_no_placement(self):
        sensor = SensorGeometry(sensors(), pose_dropout=(.09, .11), max_pose_gap_s=.15)
        self.assertIsNone(sensor.camera_at("go2_front", .1))
        self.assertIsNone(sensor.camera_at("go2_front", -.01))
        self.assertIsNone(sensor.camera_at("go2_front", .21))
        depth, info = sensor.lidar_depth(.21, np.eye(4), K)
        self.assertIsNone(depth)
        self.assertEqual(info["range_status"], "no_fresh_scan")
        missing_lidar_pose = SensorGeometry(sensors(), pose_dropout=(0, .01))
        depth, info = missing_lidar_pose.lidar_depth(.15, np.eye(4), K)
        self.assertIsNone(depth)
        self.assertEqual(info["range_status"], "missing_lidar_pose")

    def test_foreground_and_background_can_share_a_projected_mask(self):
        depth = np.zeros((15, 15))
        mask = np.ones_like(depth, dtype=bool)
        depth[4, 4:7], depth[6, 4:11] = 2., 5.
        frame = Frame("fixed", 1., "rgb", K, np.eye(4), depth)
        obs = observe(frame, "box", 1., [0, 0, 15, 15], mask, sparse=True)
        self.assertEqual(obs["geometry"], "ambiguous_lidar_foreground")
        self.assertIsNone(obs["position_m"])
        depth[4, 4:7] = 0.
        self.assertEqual(observe(frame, "box", 1., [0, 0, 15, 15], mask, sparse=True)["support_pixels"], 7)

    def test_invalid_sensor_ranges_are_rejected(self):
        for value in (np.nan, np.inf, -.1, .05, 100.):
            data = sensors()
            data["lidar_ranges_m"][0, 0] = value
            with self.subTest(value=value), self.assertRaisesRegex(ValueError, "LiDAR ranges"):
                SensorGeometry(data)


class ReplayTest(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name)
        self.capture = self.root / "capture"
        self.baseline = self.root / "baseline"
        self.capture.mkdir()
        (self.baseline / "masks").mkdir(parents=True)
        np.savez(self.capture / "sensors.npz", **sensors())
        self.digest = lambda path: hashlib.sha256(path.read_bytes()).hexdigest()
        Image.new("RGB", (15, 15)).save(self.capture / "frame.png")
        Image.new("1", (15, 15), color=1).save(self.baseline / "masks/box.png")
        np.save(self.capture / "depth.npy", np.full((15, 15), 3, dtype=np.float32))
        pose = np.eye(4)
        pose[0, 3] = 99  # Oracle-only poison must never enter estimated modes.
        source = {"id": "frame", "camera": "go2_front", "time_s": .15, "rgb": "frame.png",
                  "intrinsics": K, "world_from_camera": pose.tolist(), "depth": "depth.npy"}
        self.manifest = {"version": 1, "sensors_schema": SCHEMA, "sensors": "sensors.npz",
                         "sensors_sha256": self.digest(self.capture / "sensors.npz"), "frames": [source]}
        (self.capture / "frames.json").write_text(json.dumps(self.manifest))
        obs = {"label": "box", "score": .9, "bbox_xyxy": [0, 0, 15, 15], "mask": "masks/box.png",
               "position_m": [999]*3, "object_id": "old-id"}
        self.saved = {"schema": "wendy.simlab.perception.v1", "origin": "simulated",
                      "models": {}, "labels": ["box"], "threshold": .25, "capture": "../capture",
                      "capture_sha256": self.digest(self.capture / "frames.json"),
                      "frames": [{"id": "frame", "camera": "go2_front", "time_s": .15,
                                  "rgb": "frame.png", "rgb_sha256": self.digest(self.capture / "frame.png"),
                                  "observations": [obs]}]}
        self.save()

    def save(self):
        (self.baseline / "observations.json").write_text(json.dumps(self.saved))

    def run_comparison(self, name="comparison", **kwargs):
        return replay_trials(self.capture, self.baseline, self.root / name, **kwargs)

    def test_preserves_2d_evidence_and_ignores_oracle_in_estimated_modes(self):
        reports = self.run_comparison()
        frames = [reports[mode]["frames"][0] for mode in MODES]
        self.assertEqual([f["observations"][0]["support_pixels"] for f in frames], [225, 225, 9])
        np.testing.assert_allclose([f["observations"][0]["position_m"][0] for f in frames],
                                   [99., .3, 0.], atol=1e-7)
        hashes = set()
        for mode, f in zip(MODES, frames):
            [obs] = f["observations"]
            self.assertEqual(obs["object_id"], "object-1")
            hashes.add(self.digest(self.root / "comparison" / mode / obs["mask"]))
        self.assertEqual(hashes, {self.digest(self.baseline / "masks/box.png")})
        self.assertIsNone(frames[-1]["depth_sha256"])
        self.assertEqual(frames[-1]["range_source"], "projected_robot_lidar")
        path = self.root / "comparison" / "estimated_lidar" / frames[-1]["registered_depth"]
        self.assertEqual(self.digest(path), frames[-1]["registered_depth_sha256"])
        self.assertEqual(np.count_nonzero(np.load(path, allow_pickle=False)), 9)

    def test_no_pose_and_sparse_rejection_keep_the_original_mask(self):
        reports = self.run_comparison(clock_offset_s=.2)
        for mode in MODES[1:]:
            frame = reports[mode]["frames"][0]
            self.assertIsNone(frame["world_from_camera"])
            self.assertEqual(frame["pose_status"], "unavailable")
            self.assertEqual(frame["observations"][0]["geometry"], "image_only")
            self.assertTrue(frame["observations"][0]["mask"])
        self.assertIsNone(reports["estimated_lidar"]["frames"][0]["registered_depth"])
        sparse = self.run_comparison("low-support", min_lidar_points=10)["estimated_lidar"]
        obs = sparse["frames"][0]["observations"][0]
        self.assertEqual(obs["geometry"], "insufficient_lidar")
        self.assertIsNone(obs["position_m"])

    def test_rejects_different_frame_bytes_and_saved_mask_digest(self):
        Image.new("RGB", (15, 15), color="blue").save(self.capture / "frame.png")
        with self.assertRaisesRegex(ValueError, "different RGB"):
            self.run_comparison()
        self.saved["frames"][0]["rgb_sha256"] = self.digest(self.capture / "frame.png")
        self.saved["frames"][0]["observations"][0]["mask_sha256"] = "incorrect"
        self.save()
        with self.assertRaisesRegex(ValueError, "mask changed"):
            self.run_comparison()
        self.assertFalse((self.root / "comparison").exists())


if __name__ == "__main__":
    unittest.main()
