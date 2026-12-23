"""Check the motion authority boundary without running a simulator."""

import unittest
from unittest.mock import patch

from search_motion import SearchMotion


class SearchMotionTests(unittest.TestCase):
    def setUp(self):
        self.now = 0.0
        self.commands = []
        self.motion = SearchMotion(
            lambda *v: self.commands.append(v), {}, clock=lambda: self.now,
            wall_clock_ns=lambda: round(self.now*1e9)
        )

    def move(self, **overrides):
        self.motion.command(
            {
                "id": 1,
                "kind": "move",
                "forward": 0.0,
                "yaw": 0.2,
                "lease_ms": 200,
                "expires_unix_nanos": 200_000_000,
                **overrides,
            }
        )

    def test_expired_lease_stops_without_another_worker_message(self):
        self.move()
        self.now = 0.19
        self.motion.tick()
        self.assertEqual(self.commands[-1], (0, 0, 0.2))
        self.now = 0.2
        with self.assertRaisesRegex(ValueError, "lease expired"):
            self.motion.tick()
        self.assertEqual(self.commands[-1], (0, 0, 0))

    def test_invalid_motion_cannot_reach_actuator(self):
        for overrides in (
            {"yaw": 0.81},
            {"forward": 0.33},
            {"lease_ms": 201},
            {"lease_ms": 0},
            {"yaw": float("nan")},
            {"yaw": True},
            {"lateral": float("nan")},
            {"lateral": True},
            {"lateral": .301},
            {"expires_unix_nanos": 0},
            {"expires_unix_nanos": True},
            {"expires_unix_nanos": 201_000_000},
        ):
            with self.subTest(overrides=overrides), self.assertRaises(ValueError):
                self.move(**overrides)
        self.assertEqual(self.commands, [])

    def test_receipt_latency_cannot_restart_native_deadline(self):
        self.now = .15
        self.move()
        self.assertAlmostEqual(self.motion.deadline, .2)
        self.now = .2
        with self.assertRaisesRegex(ValueError, 'lease expired'):
            self.motion.tick()
        self.assertEqual(self.commands[-1], (0., 0., 0.))

    def test_expired_authority_cannot_be_renewed_before_tick(self):
        self.move()
        self.now = .2
        with self.assertRaisesRegex(ValueError, 'lease expired'):
            self.move(id=2, expires_unix_nanos=400_000_000)
        with self.assertRaisesRegex(ValueError, 'authority expired'):
            self.move(id=3, expires_unix_nanos=400_000_000)
        self.assertEqual(self.commands[-1], (0., 0., 0.))

    def test_explicit_g1_lateral_command_and_stop_keep_all_three_axes(self):
        self.move(forward=.2, lateral=-.15, yaw=-.1)
        self.assertEqual(self.commands[-1], (.2, -.15, -.1))
        self.motion.command({"id": 2, "kind": "stop"})
        self.assertEqual(self.commands[-1], (0., 0., 0.))

    def test_lateral_command_requires_g1_capability(self):
        with patch("search_motion.SEARCH_PROFILE", dict(walk_speed=.2, turn_speed=.4)):
            with self.assertRaisesRegex(ValueError, "motion profile"):
                self.move(lateral=.01)
        self.assertEqual(self.commands, [])

    def test_old_command_cannot_restore_motion_after_stop(self):
        self.move()
        self.motion.command({"id": 2, "kind": "stop"})
        with self.assertRaisesRegex(ValueError, "repeated"):
            self.move()
        self.now = 100
        self.motion.tick()
        self.assertEqual(self.commands[-1], (0, 0, 0))


if __name__ == "__main__":
    unittest.main()
