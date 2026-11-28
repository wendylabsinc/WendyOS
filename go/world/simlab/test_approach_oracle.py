import tempfile
import unittest
import xml.etree.ElementTree as ET
from pathlib import Path
from types import SimpleNamespace

from go.world.simlab.go2_scene.approach_oracle import ApproachOracle, approach_scene

try:
    import mujoco
except ImportError:
    mujoco = None


ROOM = """<mujoco>
  <option gravity="0 0 0" timestep=".002"/>
  <worldbody>
    <geom name="case2" type="box" pos="2 -1.75 .23" size=".2 .2 .23"/>
    <geom name="caseband2" type="box" pos="2 -1.75 .36" size=".21 .21 .02"
          contype="0" conaffinity="0"/>
    <body name="base" pos="0 -1.75 .23"><freejoint/>
      <geom type="sphere" size=".1"/>
    </body>
  </worldbody>
</mujoco>"""


class ApproachLayoutTests(unittest.TestCase):
    def test_move_box_and_band_together_without_editing_source(self):
        with tempfile.TemporaryDirectory() as temporary:
            source = Path(temporary) / "scene.xml"
            source.write_text(ROOM)
            (source.parent / "policy").mkdir()
            with approach_scene(source, "original") as original:
                self.assertEqual(original, source.resolve())
            with approach_scene(source, "moved") as moved:
                tree = ET.parse(moved)
                box, band = tree.findall("worldbody/geom")
                self.assertEqual(box.get("pos"), "3.1 0.95 .23")
                self.assertEqual(band.get("pos"), "3.1 0.95 .36")
                self.assertTrue((moved.parent / "policy").samefile(source.parent / "policy"))
            self.assertEqual(source.read_text(), ROOM)
            self.assertFalse(moved.exists())


@unittest.skipUnless(mujoco, "requires MuJoCo")
class ApproachOracleTests(unittest.TestCase):
    def setUp(self):
        model = mujoco.MjModel.from_xml_string(ROOM)
        self.sim = SimpleNamespace(model=model, data=mujoco.MjData(model), mode="standing")
        self.oracle = ApproachOracle(self.sim)

    def step(self, n=1):
        for _ in range(n):
            mujoco.mj_step(self.sim.model, self.sim.data)
            self.oracle.observe_step()

    def test_scores_final_settled_clearance(self):
        self.sim.data.qpos[0] = 1
        self.step()
        self.assertFalse(self.oracle.report()["stopped"])
        self.step(130)
        passing = self.oracle.report()
        self.assertAlmostEqual(passing["final_clearance_m"], .7)
        self.assertTrue(passing["passed"])
        self.sim.data.qpos[0] = 0
        self.step()
        self.assertFalse(self.oracle.report()["passed"])

    def test_contact_is_latched_after_retreat(self):
        self.sim.data.qpos[0] = 1.72
        self.step()
        self.sim.data.qpos[0] = 1
        self.sim.data.qvel[:] = 0
        self.step(130)
        result = self.oracle.report()
        self.assertTrue(result["touched_target"])
        self.assertTrue(result["stopped"])
        self.assertFalse(result["passed"])

    def test_starting_in_range_cannot_pass_an_approach(self):
        self.sim.data.qpos[0] = 1
        self.oracle = ApproachOracle(self.sim)
        self.step(130)
        self.assertFalse(self.oracle.report()["passed"])

    def test_rotation_or_translation_restarts_settling_window(self):
        self.sim.data.qpos[0] = 1
        for dof, value in ((3, .2), (0, .1)):
            self.sim.data.qvel[:] = 0
            self.step(130)
            self.assertTrue(self.oracle.report()["passed"])
            self.sim.data.qvel[dof] = value
            self.step()
            self.assertFalse(self.oracle.report()["stopped"])
        self.sim.data.qvel[:] = 0
        self.sim.mode = "fallen"
        self.step(130)
        self.assertFalse(self.oracle.report()["stopped"])

    def test_skipped_contact_evidence_is_rejected(self):
        mujoco.mj_step(self.sim.model, self.sim.data)
        with self.assertRaisesRegex(ValueError, "final physics step"):
            self.oracle.report()
        with self.assertRaisesRegex(ValueError, "every physics step"):
            self.step()
