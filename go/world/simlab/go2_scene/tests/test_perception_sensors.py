"""Check the sensor archive against independent rendered depth and exposure poses."""

import hashlib
import json
import os
from pathlib import Path
import sys
import tempfile
import unittest

import numpy as np

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from perception_capture import capture


@unittest.skipUnless(os.environ.get("WENDY_SIM_GO2_SCENE"), "requires the prepared Go2 room")
class RobotSensorsTests(unittest.TestCase):
    def test_sensor_history_and_optical_geometry(self):
        scene = Path(os.environ["WENDY_SIM_GO2_SCENE"])
        with tempfile.TemporaryDirectory() as tmp:
            out = Path(tmp) / "sensors"
            frames = capture(scene, out, [0, 4.008], 256, 144, sensor_seed=11)
            manifest = json.loads((out / "frames.json").read_text())
            path = out / manifest["sensors"]
            self.assertEqual(manifest["sensors_sha256"], hashlib.sha256(path.read_bytes()).hexdigest())
            with np.load(path, allow_pickle=False) as archive:
                data = dict(archive)
            self.assertEqual(manifest["sensors_schema"], data["schema"].item())
            poses, sweeps = data["pose_time_s"], data["lidar_time_s"]
            np.testing.assert_allclose(np.diff(poses), .02, atol=1e-9)
            np.testing.assert_allclose(np.diff(sweeps), .2, atol=1e-9)
            at = frames[-1]["time_s"]
            self.assertGreaterEqual(poses[-1], at + .25 - 1e-9)
            around = np.searchsorted(poses, at)
            self.assertLess(poses[around-1], at)
            self.assertGreater(poses[around], at)
            self.assertFalse((out / "truth").exists())
            np.testing.assert_allclose(np.linalg.norm(data["body_up_unit"], axis=1), 1)
            np.testing.assert_allclose(np.linalg.det(data["odom_from_base"][:, :3, :3]), 1)
            measured = data["world_from_odom"] @ data["odom_from_base"][around] @ data["base_from_camera"]
            self.assertGreater(np.linalg.norm(measured[:3, 3] - np.array(frames[-1]["world_from_camera"])[:3, 3]), .01)
            np.testing.assert_allclose(data["world_from_fixed_camera"], frames[0]["world_from_camera"])
            # Body frame at reset coincides with the surveyed starting datum.
            np.testing.assert_allclose(data["world_from_odom"] @ data["base_from_camera"],
                                       frames[1]["world_from_camera"], atol=1e-7)
            self.assertEqual(data["lidar_ranges_m"].shape, (len(sweeps), 9000))
            k = frames[1]["intrinsics"]
            depth = np.load(out / frames[1]["depth"])
            ranges = data["lidar_ranges_m"][0]
            self.assertGreater(np.count_nonzero(ranges == 0), 1000)
            hits = ranges > 0
            points = data["lidar_directions"][hits] * ranges[hits, None]
            camera_from_lidar = np.linalg.inv(data["base_from_camera"]) @ data["base_from_lidar"]
            xyz = np.einsum("ij,kj->ki", camera_from_lidar[:3, :3], points) + camera_from_lidar[:3, 3]
            x, y, z = xyz[xyz[:, 2] > .10].T
            u, v = np.rint(k["fx"] * x / z + k["cx"]).astype(int), np.rint(k["fy"] * y / z + k["cy"]).astype(int)
            inside = (u >= 0) & (u < k["width"]) & (v >= 0) & (v < k["height"])
            residuals = np.abs(z[inside] - depth[v[inside], u[inside]])
            self.assertGreater(len(residuals), 100)
            self.assertLess(np.median(residuals), .03)

    def test_seed_changes_measurements_without_changing_camera_frames(self):
        scene = Path(os.environ["WENDY_SIM_GO2_SCENE"])
        with tempfile.TemporaryDirectory() as tmp:
            packets = []
            frames = []
            for index, seed in enumerate((7, 7, 23, None)):
                out = Path(tmp) / str(index)
                frames.append(capture(scene, out, [.2], 128, 72, sensor_seed=seed))
                if seed is not None:
                    with np.load(out / "sensors.npz", allow_pickle=False) as archive:
                        packets.append(dict(archive))
                else:
                    self.assertFalse((out / "sensors.npz").exists())
            self.assertTrue(all(recorded == frames[0] for recorded in frames))
            for key in packets[0]:
                np.testing.assert_array_equal(packets[0][key], packets[1][key])
            self.assertFalse(np.array_equal(packets[0]["odom_from_base"], packets[2]["odom_from_base"]))
            self.assertFalse(np.array_equal(packets[0]["lidar_ranges_m"], packets[2]["lidar_ranges_m"]))


if __name__ == "__main__":
    unittest.main()
