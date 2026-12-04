from pathlib import Path
import tempfile
import unittest

from qwen_report import write_report


class ProximityReportTests(unittest.TestCase):
    def render(self, report):
        with tempfile.TemporaryDirectory() as directory:
            return write_report(report, Path(directory)).read_text()

    def test_final_clearance_can_fail_even_after_passing_nearby(self):
        proximity = {"target": "floor <boxes>", "geoms": ["case&lid", "stack"],
                     "max_m": .5, "initial_m": 2., "closest_m": .4, "final_m": .8,
                     "passed": False}
        html = self.render({"proximity": proximity, "steps": [{"proximity_m": .4},
                                                              {"proximity_m": .8}]})
        self.assertIn('Distance to floor &lt;boxes&gt; · <strong class="bad">Failed</strong>', html)
        self.assertIn("case&amp;lid, stack", html)
        self.assertIn("Maximum final distance</dt><dd>0.5 m", html)
        self.assertIn("Initial</dt><dd>2 m", html)
        self.assertIn("Closest recorded</dt><dd>0.4 m", html)
        self.assertIn("Final</dt><dd>0.8 m", html)
        self.assertIn("Target clearance after action</dt><dd>0.4 m", html)
        self.assertNotIn("Review the frames to judge the goal", html)

    def test_touching_target_and_missing_end_measurement(self):
        html = self.render({"proximity": {"target": "crate", "max_m": .1,
                                          "final_m": 0, "passed": True}})
        self.assertIn('Distance to crate · <strong class="good">Passed</strong>', html)
        self.assertIn("Final</dt><dd>0 m", html)
        html = self.render({"error": "camera unavailable", "proximity": {
            "target": "crate", "max_m": .1, "initial_m": .7}})
        self.assertIn("Distance to crate · Unscored", html)
        self.assertIn("Final</dt><dd>Unavailable", html)

    def test_prior_report_without_proximity(self):
        html = self.render({"steps": [{"action": "stop", "motion_ok": True}]})
        self.assertIn("Action 1 · stop", html)
        self.assertIn("Review the frames to judge the goal", html)
        self.assertNotIn("clearance", html)


if __name__ == "__main__":
    unittest.main()
