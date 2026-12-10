import math
import unittest

try:
    import mujoco
except ImportError:
    mujoco = None

from qwen_proximity import ProximityTarget, available_targets


@unittest.skipUnless(mujoco, "requires MuJoCo")
class ProximityTests(unittest.TestCase):
    def setUp(self):
        self.model = mujoco.MjModel.from_xml_string("""
        <mujoco><worldbody>
          <geom name="room_floor" type="box" size="10 10 .1" pos="0 0 -.1"/>
          <geom name="case2" type="box" size="1 .2 .5" euler="0 0 90" pos="0 3 1"/>
          <geom name="case3" type="box" size=".2 .2 .2" pos="8 8 1"/>
          <body name="esp32_mount" pos="0 0 3">
            <geom name="board" type="box" size=".2 .4 .1"/>
            <geom name="led" type="sphere" size=".05" contype="0" conaffinity="0"/>
          </body>
          <body name="base" pos="0 0 1"><freejoint/>
            <geom name="trunk" type="box" size=".3 .2 .1"/>
            <body name="foot" pos="0 .7 0">
              <geom name="toe" type="sphere" size=".1"/>
              <geom name="shoe_art" type="sphere" size=".4" contype="0" conaffinity="0"/>
            </body>
          </body>
        </worldbody></mujoco>""")
        self.data = mujoco.MjData(self.model)

    def test_rotated_box_to_robot_foot_refreshes_after_pose_changes(self):
        target = ProximityTarget(self.model, "case2")
        # The near face is at y=2, and the foot reaches y=.8.
        self.assertAlmostEqual(target.distance_m(self.data), 1.2)
        self.data.qpos[1] = 1.2
        self.assertAlmostEqual(target.distance_m(self.data), 0.)
        self.data.qpos[1] = 1.25
        self.assertEqual(target.distance_m(self.data), 0.)

    def test_target_above_robot(self):
        target = ProximityTarget(self.model, "esp32_mount")
        self.assertEqual(list(target.geom_names), ["board"])
        self.assertAlmostEqual(target.distance_m(self.data), 1.8)

    def test_group_uses_nearest_member(self):
        target = ProximityTarget(self.model, "floor-boxes")
        self.assertEqual(set(target.geom_names), {"case2", "case3"})
        self.assertAlmostEqual(target.distance_m(self.data), 1.2)
        self.data.qpos[:2] = [7, 8]
        self.assertAlmostEqual(target.distance_m(self.data), .5)

    def test_target_selection(self):
        choices = available_targets(self.model)
        self.assertIn("esp32_mount", choices)
        self.assertIn("floor-boxes", choices)
        for name in ("room_floor", "trunk", "toe", "base", "foot", "world", "led", "typo"):
            with self.subTest(target=name):
                self.assertNotIn(name, choices)
                with self.assertRaisesRegex(ValueError, "target"):
                    ProximityTarget(self.model, name)

    def test_diagonal_corner_distance(self):
        self.data.qpos[:2] = [7, 7]
        target = ProximityTarget(self.model, "case3")
        # Nearest points are the trunk corner (7.3, 7.2) and the case corner (7.8, 7.8),
        # or the sphere on the toe at (7, 7.7) pointing toward the case.
        self.assertAlmostEqual(target.distance_m(self.data),
                               min(math.hypot(.5, .6), math.hypot(.8, .1) - .1))
