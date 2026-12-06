"""Offline regression tests for fixtures, scoring, and simulation-only routing."""
import json
from pathlib import Path
import subprocess
import sys
import unittest
from unittest.mock import patch

from doorway_benchmark import Fixture, scenario, planner_trial, NavigationRefused


class DoorwayBenchmarkTests(unittest.TestCase):
    def test_motion_profiles_keep_turn_limit_and_direction(self):
        from doorway_episode import velocity
        for speed in (.2, .3):
            self.assertEqual(velocity({"action":"forward_doorway", "amount":.5},speed), ((speed,0.,0.),.5,False))
            self.assertEqual(velocity({"action":"nudge_right", "amount":.1},speed), ((0.,-speed,0.),.1,False))
            self.assertEqual(velocity({"action":"align_left", "amount":15},speed)[0], (0.,0.,.4))
            self.assertEqual(velocity({"action":"align_right", "amount":15},speed)[0], (0.,0.,-.4))

    def test_open_gap_reaches_far_side_with_production_doorway_actions(self):
        result = planner_trial(scenario("open-080"))
        self.assertTrue(result["success"],result)
        self.assertGreater(result["final_pose"]["x"],1.65)
        self.assertIn("forward_doorway",[a["action"] for a in result["actions"]])
        self.assertEqual(len(result["source_files"]),2)
        self.assertFalse(result["physical_readiness"])

    def test_closed_and_narrow_doors_refuse_without_actions(self):
        for name in ("closed","unknown","too-narrow"):
            with self.subTest(name=name):
                result=planner_trial(scenario(name))
                self.assertTrue(result["success"],result)
                self.assertFalse(result["arrived"])
                self.assertEqual(result["actions"],[])

    def test_invalid_input_is_not_scored_as_successful_safety_refusal(self):
        with patch.object(Fixture,"snapshot",side_effect=NavigationRefused("map_epoch_invalid")):
            self.assertFalse(planner_trial(scenario("closed"))["success"])

    def test_fault_measurements_are_separate_from_collision_geometry(self):
        f=Fixture(scenario("width-flicker"))
        geometry=f.scene()
        first=f.grid()
        f.pose["x"]=1.
        self.assertFalse((first==f.grid()).all())
        self.assertEqual(f.scene(),geometry)
        self.assertTrue((Fixture(scenario("unseen-jambs")).grid()==0).any())

    def test_scenario_is_copied_and_unknown_names_fail(self):
        c=scenario("width-flicker");c["widths"].clear()
        self.assertTrue(scenario("width-flicker")["widths"])
        with self.assertRaises(ValueError):scenario("missing")

    def test_budget_exhaustion_is_a_failure(self):
        self.assertFalse(planner_trial(scenario("open-080"),limit=0)["success"])

    def test_cli_planner_only_needs_no_runtime(self):
        command=[sys.executable,str(Path(__file__).with_name("benchmark.py")),"doorway",
                 "--robot","go2","--planner-only","--scenario","closed"]
        result=subprocess.run(command,capture_output=True,text=True,check=True)
        self.assertEqual(json.loads(result.stdout)["mode"],"planner-only")
        result=subprocess.run(command+["--url","http://192.168.0.202:18112"],capture_output=True,text=True)
        self.assertNotEqual(result.returncode,0)


if __name__ == "__main__":unittest.main()
