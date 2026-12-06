import json
import tempfile
import unittest
from pathlib import Path

import numpy as np

from go.world.simlab.go2_scene.perception_localization import planar
from go.world.simlab.go2_scene.recording_replay import (
    SENSOR_SCHEMA, digest, lookup_world_xy, replay_recording,
)
from go.world.simlab.go2_scene.tests.test_perception_localization import write_scans


class RecordingReplayTest(unittest.TestCase):
    def setUp(self):
        tmp = self.enterContext(tempfile.TemporaryDirectory())
        self.capture, self.output = Path(tmp) / "source", Path(tmp) / "result"
        self.capture.mkdir()
        source = self.capture / "sensors.npz"
        write_scans(source)
        manifest = {"sensors_schema": SENSOR_SCHEMA, "sensors": source.name,
                    "sensors_sha256": digest(source), "clock": "MuJoCo simulation seconds",
                    "frames": [{"camera": "go2_front"}]}
        (self.capture / "frames.json").write_text(json.dumps(manifest))

    def test_registered_grid_and_replay_use_same_frame_and_preserve_unknown(self):
        receipt = replay_recording(self.capture, self.output)
        grid = json.loads((self.output / "map.json").read_text())
        # This fixture starts at (6,-2) with 0.6 rad yaw in the source room.
        expected = planar(6., -2., .6)
        expected[2, 3] = .8
        np.testing.assert_allclose(receipt["world_from_map"], expected, atol=1e-8)
        for state, cell in (("occupied", grid["occupied_xy"][0]), ("free", grid["free_xy"][0]),
                            ("unknown", [10000, 10000])):
            xy = (np.array(cell) + .5) * grid["cell_size_m"]
            x, y, _, _ = expected @ [*xy, 0., 1.]
            result = lookup_world_xy(self.output, x, y)
            self.assertEqual(result["state"], state)
            self.assertTrue(result["matches_replay"])
            self.assertEqual(result["replay_geom"] is not None, state == "occupied")
        (self.output / "reconstructed.xml").write_text("<mujoco/>")
        with self.assertRaisesRegex(ValueError, "changed"):
            lookup_world_xy(self.output, 0., 0.)

    def test_mixed_capture_fails_before_installing_replay(self):
        with (self.capture / "sensors.npz").open("ab") as data:
            data.write(b"changed")
        with self.assertRaisesRegex(ValueError, "differs from the capture"):
            replay_recording(self.capture, self.output)
        self.assertFalse(self.output.exists())


if __name__ == "__main__":
    unittest.main()
