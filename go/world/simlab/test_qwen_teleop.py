import json
import math
import os
import sys
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import qwen_teleop as teleop


class Decisions(unittest.TestCase):
    def choose(self, content, **envelope):
        response = {"model": teleop.MODEL, "done": True, "message": {"content": content}}
        with patch.object(teleop, "post", return_value={**response, **envelope}):
            return teleop.choose(teleop.MODEL, "Turn then stop", [], b"camera fixture")

    def test_single_action(self):
        decision = {"action": "stop", "observation": "Shelf is centered"}
        self.assertEqual(self.choose(json.dumps(decision)), decision)

    def test_refuses_unusable_action(self):
        for content in ('not json', '[]', '{}', '{"action":"forward","observation":[]}',
                        '{"action":["stop"],"observation":"shelf"}',
                        '{"action":"jump","observation":"shelf"}',
                        '{"action":"stop","observation":"shelf","speed":5}'):
            with self.subTest(content=content), self.assertRaises(ValueError):
                self.choose(content)

    def test_response_must_be_complete_and_from_selected_model(self):
        for envelope in ({"done": False}, {"done": "false"}, {"model": "another-model"}):
            with self.subTest(envelope=envelope), self.assertRaises(ValueError):
                self.choose('{"action":"stop","observation":"shelf"}', **envelope)

    def test_refuses_conflicting_actions(self):
        with self.assertRaises(ValueError):
            self.choose('{"action":"stop","action":"forward","observation":"shelf"}')


class MeasuredMotion(unittest.TestCase):
    def test_proximity_thresholds(self):
        self.assertEqual(teleop.proximity_expectation("case2", "0"), ("case2", 0))
        for threshold in ("-0.01", "nan", "inf", "large"):
            with self.subTest(threshold=threshold), self.assertRaises(ValueError):
                teleop.proximity_expectation("case2", threshold)

    def test_body_axes_rotate_with_robot(self):
        before = [3, -2, math.pi / 2]
        # At +90 degrees, world +Y lies forward and world -X lies left.
        delta = teleop.motion(before, [2.5, -1.7, math.pi / 2])
        self.assertAlmostEqual(delta["forward_m"], .3)
        self.assertAlmostEqual(delta["left_m"], .5)
        self.assertTrue(teleop.moved_as_requested("strafe_left", delta))
        self.assertFalse(teleop.moved_as_requested("strafe_right", delta))

    def test_yaw_wraps_at_pi(self):
        delta = teleop.motion([0, 0, math.radians(178)], [0, 0, math.radians(-176)])
        self.assertAlmostEqual(delta["yaw_deg"], 6)
        self.assertTrue(teleop.moved_as_requested("turn_left", delta))
        self.assertFalse(teleop.moved_as_requested("turn_right", delta))

    def test_stop_checks_net_translation_and_rotation(self):
        def stopped(x, y, yaw):
            return teleop.moved_as_requested("stop", {"forward_m": x, "left_m": y, "yaw_deg": yaw})
        self.assertTrue(stopped(.02, .02, 1))
        self.assertFalse(stopped(.04, .04, 0))
        self.assertFalse(stopped(0, 0, -4))

    def test_nonfinite_pose_never_counts_as_movement(self):
        for delta in ({"forward_m": math.inf, "left_m": 0, "yaw_deg": 0},
                      {"forward_m": .2, "left_m": math.nan, "yaw_deg": 0}):
            with self.subTest(delta=delta):
                self.assertFalse(teleop.moved_as_requested("forward", delta))


@unittest.skipUnless(os.getenv("WENDY_SIM_GO2_SCENE"), "set WENDY_SIM_GO2_SCENE to a prepared scene.xml")
class SimulatedApproach(unittest.TestCase):
    def test_final_clearance_through_the_remote(self):
        scene = Path(os.environ["WENDY_SIM_GO2_SCENE"]).resolve()
        go2 = Path(__file__).resolve().parents[2] / "simulator/go2"
        sys.path.insert(0, str(go2))
        self.addCleanup(sys.path.remove, str(go2))
        approach = ["turn_right", *(["forward"] * 7)]
        # The second route passes inside the threshold, then backs away before stopping.
        for route, should_pass in [(approach + ["stop"], True), (approach + ["backward", "stop"], False)]:
            with self.subTest(route=route), tempfile.TemporaryDirectory() as directory:
                decisions = [{"action": action, "observation": "scripted test driver"} for action in route]
                with patch.object(teleop, "choose", side_effect=decisions):
                    result = teleop.run(scene, go2 / "examples/teleop", Path(directory), "test-driver",
                                        "Approach the tan floor box", route, len(route), ("case2", .85))
                report = json.loads((Path(directory) / "report.json").read_text())
                self.assertEqual(result, should_pass)
                self.assertLessEqual(report["proximity"]["closest_m"], .85)
                self.assertEqual(report["checks"]["final_proximity"], should_pass)
                self.assertTrue(report["checks"]["motion_matches_actions"])
