"""Numerical checks for the offline camera-candidate gate, with no devices."""
import unittest
import importlib.util
from pathlib import Path

import cv2
import numpy as np

spec = importlib.util.spec_from_file_location("fit_camera", Path(__file__).with_name("fit-camera.py"))
module = importlib.util.module_from_spec(spec)
spec.loader.exec_module(module)
fit = module.fit


class CameraCandidateTests(unittest.TestCase):
    def observations(self, narrow=False):
        rng = np.random.default_rng(11)
        xyz = rng.uniform([-2, -1, 3], [2, 1, 7], size=(160, 3))
        if narrow:
            xyz[:, :2] *= .08
        camera = np.array([[620., 0, 320], [0, 620, 240], [0, 0, 1.]])
        uv = cv2.projectPoints(xyz, np.zeros(3), np.zeros(3), camera, np.array([-.08, 0, 0, 0, 0]))[0].reshape(-1, 2)
        uv += rng.normal(0, .15, uv.shape)
        return [{"point3D_id": i, "xyz_unscaled": x.tolist(), "pixel": point.tolist(), "reference_views": 2}
                for i, (x, point) in enumerate(zip(xyz, uv)) if 5 < point[0] < 635 and 5 < point[1] < 475]

    def test_bounded_fit_recovers_independent_landmarks(self):
        result = fit(self.observations(), 640, 480, bounded=True)
        self.assertTrue(result["accepted_visual_candidate"], result)
        self.assertLess(result["check_p90_px"], 1)
        self.assertLess(abs(result["camera_matrix"][0][0] - 620), 10)
        self.assertFalse(result["calibration_activated"])
        self.assertFalse(result["qualified_for_navigation"])

    def test_inconsistent_pairs_are_rejected(self):
        rows = self.observations()
        points = [row["pixel"] for row in rows]
        np.random.default_rng(9).shuffle(points)
        for row, point in zip(rows, points):
            row["pixel"] = point
        self.assertFalse(fit(rows, 640, 480, bounded=True)["accepted_visual_candidate"])

    def test_low_error_in_a_small_patch_cannot_calibrate_floor(self):
        result = fit(self.observations(narrow=True), 640, 480, bounded=True)
        self.assertFalse(result["accepted_visual_candidate"])
        self.assertFalse(result["calibration_activated"])


if __name__ == "__main__":
    unittest.main()
