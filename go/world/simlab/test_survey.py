"""Replay a phone-free Go2 survey and check measurements against the authored room."""

import json
import os
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

SRC = Path(__file__).resolve().parent / "go2_scene"
SCENE = os.environ.get("WENDY_SIM_GO2_SCENE")


@unittest.skipUnless(SCENE, "set WENDY_SIM_GO2_SCENE to a prepared room")
class Go2Survey(unittest.TestCase):
    def test_record_map_and_score(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            scene = Path(SCENE).resolve()
            recording, output = root / "recording", root / "map"

            def run(script, *args):
                return subprocess.check_output(
                    [sys.executable, str(SRC / script), *args], cwd=root
                )

            run("survey.py", "--scene", scene, "--out", recording, "--seed", "42")
            # The reconstruction receives only the sensor archive. Moving it also
            # checks that no scene or truth file is discovered beside the recording.
            archive = recording / "survey.npz"
            isolated = root / "survey.npz"
            archive.rename(isolated)
            run("reconstruct.py", isolated, "--out", output)
            isolated.rename(archive)
            score = json.loads(
                run(
                    "score_survey.py",
                    "--scene",
                    scene,
                    "--recording",
                    recording,
                    "--map",
                    output,
                )
            )
            self.assertGreater(score["path_m"], 4)
            self.assertGreater(score["keyframes"], 20)
            self.assertLess(score["mapped_rmse_m"], 0.04)
            self.assertLess(score["mapped_rmse_m"], 0.5 * score["odometry_rmse_m"])
            self.assertGreater(score["heldout_structure_returns"], 300)
            self.assertGreater(score["heldout_within_8cm"], 0.90)
            self.assertLess(score["mapped_structure_p95_error_m"], 0.04)
            if "scene_door_width_m" in score:
                self.assertEqual(score["lidar_door_crossings"], 2)
                self.assertAlmostEqual(
                    score["measured_door_width_m"],
                    score["scene_door_width_m"],
                    delta=0.05,
                )


if __name__ == "__main__":
    unittest.main()
