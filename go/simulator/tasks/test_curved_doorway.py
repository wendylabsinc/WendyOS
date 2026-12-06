"""Guard regressions for experimental, actuator-free curve feasibility."""
import math
import unittest
from unittest.mock import patch

import numpy as np

from curved_doorway import candidates, footprint_clear, plan
from doorway_benchmark import Fixture, scenario


class CurvedDoorwayTests(unittest.TestCase):
    def test_curves_have_forward_start_finish_and_goal(self):
        paths = list(candidates())
        self.assertEqual(len(paths), 73)
        for path in paths:
            np.testing.assert_allclose(path[0, :3], [0, 0, 0], atol=1e-12)
            np.testing.assert_allclose(path[-1, :3], [3, 0, 0], atol=1e-12)
            self.assertTrue(np.isfinite(path).all())

    def test_body_not_just_center_and_unknown_cells_block(self):
        cells = np.ones((320, 320), dtype=np.uint8)
        pose = dict(x=0., y=0., yaw_rad=0.)
        cells[163, 161] = 2  # Front corner; center remains on free floor.
        self.assertFalse(footprint_clear(cells, pose))
        cells[163, 161] = 0
        self.assertFalse(footprint_clear(cells, pose))
        cells[163, 161] = 1
        cells[160, 164] = 2
        self.assertTrue(footprint_clear(cells, pose))
        pose['yaw_rad'] = math.pi/2
        self.assertFalse(footprint_clear(cells, pose, margin=.04))

    def test_closed_unknown_narrow_never_offer_path(self):
        for name in ('closed', 'unknown', 'too-narrow'):
            with self.subTest(name=name):
                self.assertIsNone(plan(Fixture(scenario(name)))['path'])

    def test_front_gate_remains_independent_and_pose_is_restored(self):
        fixture = Fixture(scenario('leaf-obstruction'))
        original = dict(fixture.pose)
        straight = next(candidates())
        with patch('curved_doorway.candidates', return_value=iter([straight])):
            result = plan(fixture)
        self.assertIsNone(result['path'])
        self.assertEqual(result['rejected'], {'controller_clearance':1})
        self.assertEqual(fixture.pose, original)

    def test_width_loss_blocks_even_with_body_clearance(self):
        fixture = Fixture(scenario('width-flicker'))
        with patch('curved_doorway.candidates', return_value=iter([next(candidates())])):
            result = plan(fixture)
        self.assertIsNone(result['path'])
        self.assertEqual(result['rejected'], {'doorway_too_narrow':1})

    def test_open_gap_path_is_not_claimed_as_arrival(self):
        from curved_doorway import trial
        with patch('curved_doorway.candidates', return_value=iter([next(candidates())])):
            result = trial(scenario('open-080'))
        self.assertTrue(result['path_found'])
        self.assertFalse(result['arrived'])
        self.assertFalse(result['physical_readiness'])
