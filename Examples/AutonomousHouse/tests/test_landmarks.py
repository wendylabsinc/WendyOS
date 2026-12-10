import json
import os
from pathlib import Path
import tempfile
import struct
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import numpy as np

from house.landmarks import Training, fit_scan, partitions, probability, rootsift, save, digest, landmark_colors, color_features, image_colors, nominal_lens


class LandmarkTests(unittest.TestCase):
    def test_nominal_fov_scales_with_image_and_rejects_crops_or_invalid_values(self):
        profile = dict(nominal_horizontal_fov_deg=85, width=2048, height=1536)
        full = nominal_lens(profile, 2048, 1536)
        half = nominal_lens(profile, 1024, 768)
        np.testing.assert_allclose(full[:4], half[:4]*2)
        self.assertAlmostEqual(full[0], 2048/(2*np.tan(np.deg2rad(85)/2)))
        self.assertIsNone(nominal_lens(profile, 1280, 720))
        for fov in [0, -85, float('nan'), 180]:
            self.assertIsNone(nominal_lens(dict(profile, nominal_horizontal_fov_deg=fov), 2048, 1536))
        self.assertIsNone(nominal_lens(None, 2048, 1536))

    def test_splat_color_association_keeps_missing_color_distinct_from_black(self):
        scan = SimpleNamespace(gaussians=struct.pack('<3f3hH4B', 1, 2, 3, 0, 32767, 0, 100, 255, 0, 0, 0))
        colors = landmark_colors(scan, np.array([[1., 2., 3.], [10., 20., 30.]]))
        np.testing.assert_array_equal(colors[0], [1., 0., 0.])
        self.assertTrue(np.isnan(colors[1]).all())
        features = color_features(np.zeros((2, 5)), np.array([[0, 0], [1, 0]]), colors, colors)
        np.testing.assert_array_equal(features[:, -1], [1., 0.])
        self.assertTrue(np.isfinite(features).all())

    def test_color_patches_preserve_rgb_and_chromaticity_tolerates_exposure(self):
        rgb = np.full((8, 8, 3), [200, 80, 40], dtype=np.uint8)
        colors = image_colors(rgb, [SimpleNamespace(pt=(0., 0.), size=4.)])
        np.testing.assert_allclose(colors[0], np.array([200, 80, 40])/255.)
        features = color_features(np.zeros((1, 5)), np.array([[0, 0]]), colors*.5, colors)
        self.assertAlmostEqual(features[0, 5], 0., places=6)
        self.assertGreater(features[0, 6], 0.)

    def test_training_refuses_mac_and_non_device_execution(self):
        with patch.dict(os.environ, {'HOUSE_ON_DEVICE': '1'}), patch('house.landmarks.platform.system', return_value='Darwin'):
            with self.assertRaisesRegex(ValueError, 'deployed Wendy app'):
                fit_scan('/missing', Path('/missing'))
        with patch.dict(os.environ, {'HOUSE_ON_DEVICE': '0'}):
            with self.assertRaisesRegex(ValueError, 'deployed Wendy app'):
                fit_scan('/missing', Path('/missing'))

    def test_spatial_boundary_guard_separates_neighboring_partitions(self):
        xyz = np.random.default_rng(42).uniform(-3, 3, (1500, 3))
        split, keep, _ = partitions(xyz)
        for a in range(3):
            for b in range(a+1, 3):
                distance = np.linalg.norm(xyz[keep & (split == a), None]-xyz[keep & (split == b)], axis=-1)
                self.assertGreater(distance.min(), .24)

    def test_blank_descriptors_and_large_logits_are_finite(self):
        self.assertTrue(np.isfinite(rootsift(np.zeros((2,128)))).all())
        model = dict(mean=[0]*5, std=[1]*5, weights=[1]*5, bias=0)
        self.assertTrue(np.isfinite(probability(model, np.full((2,5), 1e9))).all())

    def test_restart_retains_model_marks_interrupted_run_and_checks_hash(self):
        with tempfile.TemporaryDirectory() as path:
            root = Path(path); archive = root/'scan'; archive.write_bytes(b'scan')
            folder = root/'runs'/'old'; folder.mkdir(parents=True)
            save(folder/'model.json', dict(archive_sha256=digest(archive)))
            save(folder/'report.json', {'passed': True})
            save(folder/'status.json', {'state':'running'})
            save(root/'runs'/'active.json', {'id':'old','sha256':digest(folder/'model.json')})
            service = Training(archive, root/'runs')
            self.assertIsNotNone(service.model)
            self.assertEqual(json.loads((folder/'status.json').read_text())['state'], 'interrupted')
            archive.write_bytes(b'changed')
            self.assertIsNone(Training(archive, root/'runs').model)

    def test_failed_training_does_not_replace_active_model(self):
        with tempfile.TemporaryDirectory() as path:
            root = Path(path); archive = root/'scan'; archive.write_bytes(b'scan')
            service = Training(archive, root/'runs')
            service.model = {'previous': True}
            with patch('house.landmarks.fit_scan', side_effect=ValueError('not enough data')):
                job = service.submit()
                service.worker.join(3)
            self.assertEqual(service.snapshot()['state'], 'failed')
            self.assertEqual(service.model, {'previous': True})
            self.assertFalse((root/'runs'/'active.json').exists())
            self.assertTrue((root/'runs'/job['id']/'status.json').exists())


if __name__ == '__main__':
    unittest.main()
