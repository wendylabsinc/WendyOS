import hashlib
import json
import unittest

from observer import observe


class CameraObservation(unittest.TestCase):
    def setUp(self):
        frame = b"simulated frame"
        self.inputs = {"frame.jpg": frame, "observation.json": json.dumps({
            "entity": "go2", "camera": "go2_front", "time_s": 2.5, "sequence": 12,
            "position_m": [1, 0, .34], "frame_sha256": hashlib.sha256(frame).hexdigest(),
        }).encode()}

    def test_receipt_identifies_the_device_and_measured_frame(self):
        sample = observe(self.inputs.__getitem__)
        self.assertEqual(sample["entity"], "go2")
        self.assertEqual(sample["sequence"], 12)
        self.assertEqual(sample["frame_bytes"], len(self.inputs["frame.jpg"]))

    def test_skips_frame_from_next_simulation_step(self):
        self.inputs["frame.jpg"] = b"next frame"
        self.assertIsNone(observe(self.inputs.__getitem__))
