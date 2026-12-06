import unittest
from unittest.mock import patch
import cv2
import numpy as np

from camera_localization import intrinsics, solve, localize
from fixed_camera_benchmark import RoomRenderer, look_at, placements, rotate_mount, validate
from reliability_matrix import expand, summarize


class CameraTests(unittest.TestCase):
    def fixture(self):
        rng = np.random.default_rng(42)
        xyz = rng.uniform([-2, -1.5, 3], [2, 1.5, 8], (160, 3))
        K = intrinsics(640, 480, 68)
        r, t = np.array([.08, -.12, .03]), np.array([.2, -.1, .3])
        pixels = cv2.projectPoints(xyz, r, t, K, None)[0].reshape(-1, 2)
        pixels += rng.normal(0, .3, pixels.shape)
        pixels[::7] = rng.uniform([0, 0], [640, 480], pixels[::7].shape)
        return xyz, pixels, K, -cv2.Rodrigues(r)[0].T @ t

    def test_known_and_unknown_with_outliers(self):
        xyz, pixels, K, position = self.fixture()
        for known in (K, None):
            with self.subTest(known=known is not None):
                result = solve(xyz, pixels, 640, 480, known)
                self.assertTrue(result['confident'], result)
                self.assertLess(np.linalg.norm(np.array(result['camera_to_world'])[:3, 3]-position), .04)
                self.assertLess(abs(result['hfov_deg']-68), 1.)

    def test_unknown_rejects_planar_geometry(self):
        xyz, pixels, _, _ = self.fixture()
        xyz[:, 2] = 4
        self.assertEqual(solve(xyz, pixels, 640, 480)['refusal'], 'unknown_fov_degenerate_geometry')

    def test_blank_image_abstains(self):
        result = localize(np.zeros((480, 640), dtype='uint8'), (np.empty((0, 3)), np.empty((0, 128), dtype='float32')))
        self.assertFalse(result['confident'])

    def test_unknown_boundary_does_not_inject_default_intrinsics(self):
        with patch('camera_localization.correspondences', return_value=([], [])), patch('camera_localization.solve', return_value={}) as solver:
            localize(np.zeros((480, 640), dtype='uint8'), None)
            self.assertIsNone(solver.call_args.args[4])

    def test_wrong_fov_interval_does_not_pass(self):
        xyz, pixels, _, _ = self.fixture()
        self.assertFalse(solve(xyz, pixels, 640, 480, fov_range=(90, 110))['confident'])

    def test_matrix_expands_paired_prior_modes(self):
        spec = dict(version=1, suites=[dict(name='camera', command='camera-localize', robot='go2', seeds=[0, 1], axes=dict(fov_knowledge=['known', 'unknown']))])
        cases = expand(spec)
        self.assertEqual(len(cases), 4)
        self.assertEqual({c['options']['fov_knowledge'] for c in cases}, {'known', 'unknown'})
        self.assertEqual(len({c['case_id'] for c in cases}), 4)
        with self.assertRaises(ValueError):
            validate(dict(fov_knowledge='guess'))

    def test_confident_wrong_stays_in_summary(self):
        case = dict(suite='camera', command='camera-localize', robot='g1', options={}, case_id='x', seed=0)
        report = summarize([dict(case=case, result=dict(confident=True, localization_passed=False, fov_error_deg=12))])
        self.assertEqual(report['groups'][0]['outcomes'], {'confident_wrong': 1})

    def test_pose_axes(self):
        T = look_at(np.array([1., 2., 3.]), [0., 0., 1.])
        np.testing.assert_allclose(T[:3, :3].T @ T[:3, :3], np.eye(3), atol=1e-14)
        self.assertAlmostEqual(np.linalg.det(T[:3, :3]), 1.)

    def test_rotation_offsets_preserve_mount_position(self):
        T = look_at(np.array([1., 2., 3.]), [0., 0., 1.])
        for angles in [(60, -30, 90), (-60, 30, -90), (0, 0, 180)]:
            rotated = rotate_mount(T, *angles)
            np.testing.assert_array_equal(rotated[:3, 3], T[:3, 3])
            np.testing.assert_allclose(rotated[:3, :3].T @ rotated[:3, :3], np.eye(3), atol=1e-14)
        rolled = rotate_mount(T, 0, 0, 180)
        np.testing.assert_allclose(rolled[:3, :2], -T[:3, :2], atol=1e-14)
        np.testing.assert_allclose(rolled[:3, 2], T[:3, 2], atol=1e-14)

    def test_invalid_rotation_refused(self):
        for value in (float('nan'), float('inf'), True, 181, '90'):
            with self.assertRaises(ValueError):
                validate(dict(roll_deg=value))

    def test_renderer_preserves_roll_in_rgb_and_depth(self):
        room = dict(boxes=[dict(x=.8, y=0, z=1., a=.2, size=[.4, .3, 1.])])
        renderer = RoomRenderer(room, width=320, height=320)
        try:
            T = look_at(np.array([0., -4., 2.]), [0., 0., 1.])
            K = intrinsics(320, 320, 68)
            base = renderer.render(T, K)
            for roll, turns in [(90, 1), (180, 2), (-90, 3)]:
                rotated = renderer.render(rotate_mount(T, roll_deg=roll), K)
                expected = np.rot90(base['image'], turns)
                self.assertLess(np.mean(np.abs(rotated['image'].astype(float)-expected)), 1.)
                np.testing.assert_allclose(rotated['depth'], np.rot90(base['depth'], turns), atol=.02, rtol=.005)
        finally:
            renderer.close()

    def test_rotated_depth_matches_analytic_floor_intersection(self):
        renderer = RoomRenderer(dict(boxes=[]), width=320, height=320)
        try:
            base = look_at(np.array([1., 2., 3.]), [0., 0., 0.])
            K = intrinsics(320, 320, 68)
            for yaw, pitch, roll in [(60, -30, 90), (-60, 0, -90), (0, 30, 180)]:
                T = rotate_mount(base, yaw, pitch, roll)
                depth = renderer.render(T, K)['depth']
                tested = 0
                for x, y in [(80, 80), (160, 160), (240, 240)]:
                    world_ray = T[:3, :3] @ (np.linalg.inv(K) @ [x, y, 1.])
                    if world_ray[2] >= -.2:
                        continue
                    optical_z = -T[2, 3] / world_ray[2]
                    self.assertAlmostEqual(float(depth[y, x]), optical_z, delta=.02)
                    tested += 1
                self.assertGreater(tested, 0)
        finally:
            renderer.close()

    def test_seeded_mounts_stay_on_floor_and_outside_walls(self):
        from site_project import contains, gap
        room = dict(step=.2, cells=[[0, 0]], floors=[[[-2, -2], [2, -2], [2, 2]], [[-2, -2], [2, 2], [-2, 2]]],
                    boxes=[dict(category='Wall', x=0, y=2, z=1.5, size=[2, .05, 1.5], a=0)])
        for mode in ('wall', 'corner'):
            first = placements(room, 12, 4, mode)
            second = placements(room, 12, 4, mode)
            np.testing.assert_array_equal(first, second)
            for T in first:
                x, y, z = T[:3, 3]
                self.assertTrue(any(contains(t, x, y) for t in room['floors']))
                self.assertGreater(gap(room['boxes'][0], x, y), .1)
                self.assertGreater(z, .8)


if __name__ == '__main__':
    unittest.main()
