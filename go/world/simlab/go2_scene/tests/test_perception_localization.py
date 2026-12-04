import math
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import numpy as np

from go.world.simlab.go2_scene.perception_localization import (
    _registration_deltas, planar, revise_camera_poses, xy_yaw,
)


def write_scans(path, tilt=0):
    identity = np.eye(4)
    directions = np.arange(360) * math.pi / 180
    directions = np.stack((np.cos(directions), np.sin(directions), np.zeros(360)), axis=1)
    # Returns in a 4 m x 6 m room with no camera measurements or world truth file.
    ranges = np.minimum(2 / np.maximum(abs(directions[:, 0]), 1e-9),
                        3 / np.maximum(abs(directions[:, 1]), 1e-9))
    imu_pose = identity.copy()
    c, s = math.cos(tilt), math.sin(tilt)
    imu_pose[1:3, 1:3] = [[c, -s], [s, c]]
    camera_mount = identity.copy()
    camera_mount[:3, 3] = [.2, 0, .2]
    pose = planar(6., -2., .6) @ imu_pose
    pose[2, 3] = .8
    np.savez(path, schema="wendy.simlab.go2-perception-sensors.v1",
             pose_time_s=[0., .1, .2], odom_from_base=np.tile(pose, (3, 1, 1)),
             lidar_time_s=[0., .1, .2], lidar_directions=directions, lidar_ranges_m=np.tile(ranges, (3, 1)),
             world_from_odom=identity, world_from_fixed_camera=identity,
             base_from_camera=camera_mount, base_from_lidar=identity)
    return pose @ camera_mount


class LateRegistrationTest(unittest.TestCase):
    def test_registers_first_keyframe_at_its_known_position_and_heading(self):
        first = planar(10., -2., math.pi/2)
        second = first @ planar(2., 0., .2)
        raw = {100: first, 200: second}
        # SLAM has its own starting frame. Its solution moves 1.8 m instead of 2 m.
        origin = planar(-7., 8., .7)
        optimized = origin @ planar(1.8, 0., .1)
        keys = [{"time_ns": 100, "xy_yaw": xy_yaw(origin)}, {"time_ns": 200, "xy_yaw": xy_yaw(optimized)}]
        times, delta = _registration_deltas(raw, keys)
        np.testing.assert_array_equal(times, [100, 200])
        np.testing.assert_allclose(planar(*delta[0]), np.eye(4), atol=1e-12)
        np.testing.assert_allclose(planar(*delta[1]) @ second, first @ planar(1.8, 0., .1), atol=1e-12)

    def test_exposure_receives_interpolated_planar_revision_with_original_tilt_height_and_mount(self):
        with tempfile.TemporaryDirectory() as temp:
            path = Path(temp, "sensors.npz")
            camera = write_scans(path, tilt=.16)
            raw = {0: np.eye(4), 200000000: np.eye(4)}
            keys = [{"time_ns": t, "xy_yaw": [x, 0., y]} for t, x, y in [(0, 0., 0.), (200000000, .4, .2)]]
            frames = [{"id": "mobile", "camera": "go2_front", "time_s": .1, "world_from_camera": "ignored"},
                      {"id": "fixed", "camera": "ip_camera", "time_s": .1},
                      {"id": "no-pose", "camera": "go2_front", "time_s": .15, "pose_status": "unavailable"}]
            with patch("go.world.simlab.go2_scene.perception_localization._register", return_value=(raw, keys)):
                revised, report = revise_camera_poses(path, frames)
            self.assertEqual(set(revised), {"mobile"})
            np.testing.assert_allclose(revised["mobile"], planar(.2, 0., .1) @ camera, atol=1e-12)
            self.assertEqual(report["keyframe_count"], 2)
            self.assertEqual(report["unavailable_frames"], ["no-pose"])

    def test_real_scan_mapper_preserves_stationary_source_without_an_external_datum(self):
        with tempfile.TemporaryDirectory() as temp:
            path = Path(temp, "sensors.npz")
            camera = write_scans(path)
            revised, report = revise_camera_poses(path, [{"id": "a", "camera": "go2_front", "time_s": .15}])
            self.assertGreaterEqual(report["keyframe_count"], 1)
            self.assertEqual(report["scans_with_pose"], 3)
            np.testing.assert_allclose(revised["a"], camera, atol=1e-5)


if __name__ == "__main__":
    unittest.main()
