import unittest
from unittest.mock import patch

import numpy as np

import camera_refined
from camera_localization import intrinsics


class ConsensusTests(unittest.TestCase):
    def test_duplicates_in_one_view_do_not_supply_consensus(self):
        xyz = np.array([[0., 0, 3], [.01, 0, 3]])
        pixels = np.array([[100., 100], [101., 100]])
        pairs = camera_refined.consensus_hypotheses([(xyz, pixels)])
        self.assertTrue(all(len(points) == 0 for points, _ in pairs))

    def test_consensus_combines_estimates_without_counting_duplicates(self):
        xyz = np.array([[0., 0, 3], [1, 0, 4], [0, 1, 5]])
        pixels = np.array([[100., 100], [400, 100], [100, 400]])
        pairs = camera_refined.consensus_hypotheses([
            (xyz, pixels), (xyz + [.02, 0, 0], pixels + [1., 0]),
            (xyz + [.04, 0, 0], pixels + [2., 0])])
        for points, locations in pairs:
            self.assertEqual(len(points), 3)
            np.testing.assert_allclose(points, xyz + [.02, 0, 0])
            np.testing.assert_allclose(locations, pixels + [1., 0])

    def test_conflicting_landmarks_at_the_same_pixel_are_removed(self):
        pixel = np.array([[100., 100]])
        pairs = camera_refined.consensus_hypotheses([
            (np.array([[0., 0, 3]]), pixel), (np.array([[.01, 0, 3]]), pixel),
            (np.array([[1., 0, 3]]), pixel), (np.array([[1.01, 0, 3]]), pixel)])
        self.assertTrue(all(len(points) == 0 for points, _ in pairs))

    def test_empty_reference_matches_are_valid(self):
        self.assertEqual(camera_refined.consensus_hypotheses([]), [])
        self.assertEqual(camera_refined.consensus_hypotheses([(np.empty((0, 3)), np.empty((0, 2)))]), [])

    def test_original_hypotheses_remain_available(self):
        pairs = [(np.empty((0, 3)), np.empty((0, 2)))]
        with patch('camera_refined.multiview.match_hypotheses', return_value=pairs):
            result = camera_refined.match_hypotheses(None, {})
            self.assertIs(result[0], pairs[0])

    def test_foV_is_withheld_and_poses_are_never_cached(self):
        image = np.zeros((96, 128), dtype='uint8')
        K = intrinsics(128, 96, 68)
        reference = {}
        pairs = [(np.empty((0, 3)), np.empty((0, 2)))]
        with patch('camera_refined.match_hypotheses', return_value=pairs) as matches, patch(
                'camera_multiview.solve', return_value=dict(confident=False, matches=0)) as solver:
            camera_refined.localize(image, reference, K)
            camera_refined.localize(image, reference, None)
            self.assertEqual(matches.call_count, 1)
            self.assertEqual(solver.call_count, 2)
            self.assertIs(solver.call_args_list[0].args[4], K)
            self.assertIsNone(solver.call_args_list[1].args[4])
            self.assertEqual(solver.call_args_list[1].kwargs, {'unique_support': True})
            camera_refined.localize(image + 1, reference, None)
            self.assertEqual(matches.call_count, 2)


if __name__ == '__main__':
    unittest.main()
