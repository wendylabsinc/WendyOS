"""Original command deadlines survive delivery delay and owner-thread stalls."""

import unittest

from g1_sim.simulation import Simulation


class VelocityExpiryTest(unittest.TestCase):
    def setUp(self):
        self.now = 0.
        self.sim = Simulation(monotonic=lambda: self.now)
        self.token = self.sim.arm()

    def test_physics_expires_delayed_command_without_parent_tick(self):
        self.now = .19
        self.sim.command_velocity(.3, 0, 0, self.token, expires_at=.2)
        self.sim.step()
        self.assertEqual(self.sim.command[0], .3)
        self.now = .2
        self.sim.step()
        self.assertEqual(self.sim.command.tolist(), [0., 0., 0.])
        self.assertIsNone(self.sim.owner)
        with self.assertRaises(PermissionError):
            self.sim.command_velocity(.3, 0, 0, self.token, expires_at=.4)

    def test_renewal_cannot_bypass_expiry_before_physics_tick(self):
        self.sim.command_velocity(.3, 0, 0, self.token, expires_at=.2)
        self.now = .2
        with self.assertRaises(PermissionError):
            self.sim.command_velocity(.3, 0, 0, self.token, expires_at=.4)
        self.assertEqual(self.sim.command.tolist(), [0., 0., 0.])
        self.assertIsNone(self.sim.owner)

    def test_deadline_cannot_extend_existing_watchdog(self):
        self.sim.command_velocity(.3, 0, 0, self.token, expires_at=1.)
        self.now = .2
        self.sim.step()
        self.assertIsNone(self.sim.owner)
        self.assertEqual(self.sim.command.tolist(), [0., 0., 0.])

    def test_invalid_deadline_does_not_change_command(self):
        for deadline in (0., -.1, float('nan'), float('inf'), True):
            with self.subTest(deadline=deadline), self.assertRaises(ValueError):
                self.sim.command_velocity(.3, 0, 0, self.token, expires_at=deadline)
            self.assertEqual(self.sim.command.tolist(), [0., 0., 0.])
            self.assertEqual(self.sim.owner, self.token)

    def test_clock_rollback_revokes_explicit_lease(self):
        self.sim.command_velocity(.3, 0, 0, self.token, expires_at=.2)
        self.now = .1
        self.sim.step()
        self.now = .05
        self.sim.step()
        self.assertIsNone(self.sim.owner)


if __name__ == '__main__':
    unittest.main()
