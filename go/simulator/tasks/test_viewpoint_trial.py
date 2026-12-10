"""Exercise the bounded motion loop without ROS or actuators."""
import importlib.util
import math
from pathlib import Path
from types import SimpleNamespace
import unittest
from unittest.mock import patch
import numpy as np


class Sensors:
    def __init__(self, *args, **kwargs):
        self.odom = [(10., np.array([0.,0.,0.]), None, None, None)]
        self.scan = object()
    def spin(self): pass
    def clearance(self, direction, width=.45): return 2.
    def close(self): pass


class ViewpointTrialTests(unittest.TestCase):
    def setUp(self):
        spec = importlib.util.spec_from_file_location('motion_trial_test', Path(__file__).with_name('motion_trial.py'))
        self.module = importlib.util.module_from_spec(spec)
        with patch.dict('sys.modules', {'localize_sensors':SimpleNamespace(EpisodeSensors=Sensors)}):
            spec.loader.exec_module(self.module)
        self.module.ROBOT = 'go2'
        self.module.SEARCH_PROFILE = dict(walk_speed=.2, turn_speed=.4)
        self.record, self.commands = {}, []
        self.trial = self.module.ViewpointTrial('episode', 0, 'demo', self.record, dict(strategy='adaptive-viewpoint'))
        self.drive = lambda *v: self.commands.append(v)
        self.clock = patch.object(self.module.time, 'time', return_value=10.)
        self.clock.start();self.addCleanup(self.clock.stop)
        self.trial.step(3., self.drive, None)

    def test_heading_feedback_corrects_drift_within_limit(self):
        self.trial.sensors.odom[-1] = (10., np.array([.12,0.,.1]), None,None,None)
        self.trial.step(4., self.drive, None)
        self.assertAlmostEqual(self.commands[-1][2], -.16)
        self.assertLess(self.commands[-1][1], 0)
        self.assertLessEqual(math.hypot(*self.commands[-1][:2]), .30000001)
        self.assertFalse(self.trial.done)

    def test_stale_odometry_stops(self):
        self.trial.sensors.odom[-1] = (9., np.zeros(3), None,None,None)
        with self.assertRaisesRegex(ValueError, 'fresh odometry'):
            self.trial.step(4., self.drive, None)
        self.assertEqual(self.commands[-1], (0.,0.,0.))

    def test_blocked_direction_stops(self):
        self.trial.sensors.clearance = lambda *a, **k: .5
        with self.assertRaisesRegex(ValueError, 'clearance blocked'):
            self.trial.step(4., self.drive, None)
        self.assertEqual(self.commands[-1], (0.,0.,0.))

    def test_excess_drift_does_not_count_as_completed_movement(self):
        self.trial.sensors.odom[-1] = (10., np.array([0.,.3,0.]), None,None,None)
        with self.assertRaisesRegex(ValueError, 'departed'):
            self.trial.step(4., self.drive, None)
        self.assertFalse(self.trial.done)
        self.assertEqual(self.commands[-1], (0.,0.,0.))

    def test_motion_budget_still_expires(self):
        with self.assertRaisesRegex(ValueError, 'budget'):
            self.trial.step(12., self.drive, None)
        self.assertEqual(self.commands[-1], (0.,0.,0.))
