import unittest
from unittest.mock import patch

import cv2
import numpy as np

import camera_multiview
from camera_localization import intrinsics, solve


class MultiviewTests(unittest.TestCase):
    def descriptor(self, index):
        value = np.zeros(128, dtype=np.float32)
        value[index] = 100
        return value

    def match(self, xyz, descriptors, duplicate=False):
        keys = [cv2.KeyPoint(100, 100, 5)] * (2 if duplicate else 1)
        query = np.array([self.descriptor(0)] * len(keys))
        with patch('camera_multiview.cv2.SIFT_create') as sift:
            sift.return_value.detectAndCompute.return_value = (keys, query)
            return camera_multiview.correspondences(np.zeros((480, 640), dtype='uint8'),
                (np.array(xyz, dtype=float), camera_multiview.rootsift(descriptors)))

    def test_same_landmark_in_two_reference_views_is_not_a_rival(self):
        xyz, pixels = self.match([[1, 0, 3], [1.01, 0, 3], [2, 0, 3]],
            np.array([self.descriptor(0), self.descriptor(0), self.descriptor(1)]), duplicate=True)
        self.assertEqual(len(xyz), 1)
        self.assertEqual(len(pixels), 1)

    def test_identical_descriptor_at_different_landmarks_remains_ambiguous(self):
        xyz, _ = self.match([[1, 0, 3], [2, 0, 3]],
            np.array([self.descriptor(0), self.descriptor(0)]))
        self.assertEqual(len(xyz), 0)

    def test_rootsift_ignores_descriptor_magnitude(self):
        descriptor = self.descriptor(0) + self.descriptor(1) * 2
        a = camera_multiview.rootsift(np.array([descriptor]))
        b = camera_multiview.rootsift(np.array([descriptor * 5]))
        np.testing.assert_allclose(a, b)
        self.assertAlmostEqual(float(np.linalg.norm(a)), 1.)

    def test_featureless_view_abstains_in_both_intrinsics_modes(self):
        image = np.zeros((96, 128), dtype='uint8')
        K = intrinsics(128, 96, 68)
        reference = camera_multiview.landmarks([dict(image=image, depth=np.full(image.shape, 4.),
            K=K, camera_to_world=np.eye(4))])
        for known in (K, None):
            result = camera_multiview.localize(image, reference, known)
            self.assertFalse(result['confident'])
            self.assertEqual(result['refusal'], 'insufficient_matches')

    def test_degenerate_epipolar_fit_fails_closed(self):
        points = np.zeros((12, 2))
        for error in (False, True):
            with patch('camera_multiview.cv2.findFundamentalMat', return_value=(None, None),
                       side_effect=cv2.error('!model.empty()') if error else None):
                self.assertFalse(camera_multiview.epipolar_inliers(points, points).any())

    def test_unknown_fov_is_not_filled_from_a_camera_profile(self):
        with patch('camera_multiview.correspondences', return_value=([], [])), patch('camera_multiview.solve', return_value={}) as solver:
            solver.return_value = dict(confident=False, matches=0)
            camera_multiview.localize(np.zeros((480, 640), dtype='uint8'), dict(sift=[None], orb=[None]))
            self.assertIsNone(solver.call_args.args[4])

    def test_paired_cache_reuses_matches_but_not_intrinsics_or_pose(self):
        reference = {}
        image = np.zeros((480, 640), dtype='uint8')
        K = intrinsics(640, 480, 68)
        with patch('camera_multiview.match_hypotheses', return_value=[(np.empty((0, 3)), np.empty((0, 2)))]) as matches, patch('camera_multiview.solve', return_value=dict(confident=False, matches=0)) as solver:
            camera_multiview.localize(image, reference, K)
            camera_multiview.localize(image, reference, None)
            self.assertEqual(matches.call_count, 1)
            self.assertEqual(solver.call_count, 2)
            self.assertIs(solver.call_args_list[0].args[4], K)
            self.assertIsNone(solver.call_args_list[1].args[4])
            camera_multiview.localize(image+1, reference, None)
            self.assertEqual(matches.call_count, 2)

    def test_twelve_independent_points_with_four_held_out(self):
        rng = np.random.default_rng(16)
        xyz = rng.uniform([-2, -1.5, 3], [2, 1.5, 8], (12, 3))
        K = intrinsics(640, 480, 68)
        pixels = cv2.projectPoints(xyz, np.array([.1, -.2, .03]), np.array([.2, .1, .3]), K, None)[0].reshape(-1, 2)
        result = solve(xyz, pixels, 640, 480, K, unique_support=True)
        self.assertTrue(result['confident'], result)
        self.assertEqual(result['heldout_inliers'], 4)
        wrong_check = pixels.copy()
        wrong_check[::3] += [60, -80]
        self.assertFalse(solve(xyz, wrong_check, 640, 480, K, unique_support=True)['confident'])
        # Exact pixels do not remove the stipulated measurement uncertainty.
        self.assertEqual(solve(xyz, pixels, 640, 480, None, unique_support=True)['refusal'], 'pose_uncertainty')

    def test_unknown_fov_with_well_constrained_geometry(self):
        rng = np.random.default_rng(42)
        xyz = rng.uniform([-2, -1.5, 3], [2, 1.5, 8], (160, 3))
        K = intrinsics(640, 480, 68)
        pixels = cv2.projectPoints(xyz, np.array([.08, -.12, .03]), np.array([.2, -.1, .3]), K, None)[0].reshape(-1, 2)
        pixels += rng.normal(0, .3, pixels.shape)
        result = solve(xyz, pixels, 640, 480, None, unique_support=True)
        self.assertTrue(result['confident'], result)
        self.assertLess(result['position_radius_m'], .15)
        self.assertLess(abs(result['hfov_deg']-68), 1.)


if __name__ == '__main__':
    unittest.main()
