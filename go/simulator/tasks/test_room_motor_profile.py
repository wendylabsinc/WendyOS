"""Physical model contract checks against locally verified simulator assets."""

import os
import unittest
from pathlib import Path

import numpy as np

from room_robot import RoomRobot


class MotorProfileContract(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        names = ("G1_STOCK_ASSETS", "G1_DEX3_ASSETS", "G1_EXPERT_ROLLOUT", "G1_MJLAB_ASSETS")
        if not all(os.environ.get(name) for name in names):
            raise unittest.SkipTest("Set the four G1 asset paths to run model contract checks")
        cls.assets, cls.dex3, cls.rollout, cls.mjlab = [Path(os.environ[name]) for name in names]

    def test_profile_changes_motor_inertia_only_and_reset_restores_stock(self):
        sim = RoomRobot(
            {"version": 1, "profile": "g1", "geoms": []}, self.dex3,
            self.assets, self.rollout, monotonic=lambda: 0.,
        )
        stock = sim.model.dof_armature.copy()
        friction = sim.model.dof_frictionloss.copy()
        mass = sim.model.body_mass.copy()
        limits = sim.model.actuator_ctrlrange.copy()
        sim.set_locomotion_profile("unitree-mjlab-29dof", self.mjlab)
        motors = dict(zip(sim.joint_names, sim.model.dof_armature[sim.vaddr]))
        # Independent numeric values from the pinned Unitree motor contract.
        self.assertAlmostEqual(motors["left_knee_joint"], .025101925)
        self.assertAlmostEqual(motors["right_hip_yaw_joint"], .01017752004132231)
        self.assertAlmostEqual(motors["left_elbow_joint"], .003609725)
        self.assertAlmostEqual(motors["waist_pitch_joint"], .00721945)
        self.assertAlmostEqual(motors["right_wrist_yaw_joint"], .00425)
        np.testing.assert_array_equal(sim.model.dof_armature[sim.hand_v], stock[sim.hand_v])
        np.testing.assert_array_equal(sim.model.dof_frictionloss, friction)
        np.testing.assert_array_equal(sim.model.body_mass, mass)
        np.testing.assert_array_equal(sim.model.actuator_ctrlrange, limits)
        self.assertEqual(len(sim.locomotion_provenance()["motor_dynamics"]["armature_kg_m2"]), 29)
        armed = sim.model.dof_armature.copy()
        sim.arm()
        with self.assertRaises(ValueError):
            sim.set_locomotion_profile("stock")
        np.testing.assert_array_equal(sim.model.dof_armature, armed)
        sim.reset()
        self.assertEqual(sim.locomotion_profile, "stock")
        self.assertIs(sim.policy, sim._stock_policy)
        np.testing.assert_array_equal(sim.model.dof_armature, stock)
        sim.set_locomotion_profile("unitree-mjlab-29dof", self.mjlab)
        sim.set_locomotion_profile("stock")
        np.testing.assert_array_equal(sim.model.dof_armature, stock)


if __name__ == "__main__":
    unittest.main()
