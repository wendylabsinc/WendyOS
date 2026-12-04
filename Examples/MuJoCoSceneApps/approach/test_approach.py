import hashlib
import io
import json
import math
import unittest
from unittest.mock import patch

from PIL import Image, ImageDraw

import app
import policy


class Policies(unittest.TestCase):
    def test_visual_script_uses_location_and_size(self):
        for left, right, expected in ((8, 30, "turn_left"), (92, 120, "turn_right"),
                                      (49, 77, "forward"), (12, 88, "stop")):
            with self.subTest(expected=expected):
                image = Image.new("RGB", (128, 96), (204, 224, 233))
                draw = ImageDraw.Draw(image)
                draw.rectangle((10, 10, 50, 24), fill=(174, 135, 94))  # shelf box
                draw.rectangle((left, 45, right, 62), fill=(174, 135, 94))
                frame = io.BytesIO()
                image.save(frame, format="JPEG")
                self.assertEqual(policy.decide("scripted", None, frame.getvalue())["action"], expected)

    def test_qwen_supplies_button_and_receives_only_its_own_visual_measurements(self):
        frame = b"jpeg fixture"
        decisions = [{"box": [400, 300, 600, 500]}, {"action": "turn_left", "reason": "model decision"}]
        with patch.object(policy, "chat", side_effect=decisions) as chat:
            step = policy.decide("qwen", policy.MODEL, frame)
        vision, button = chat.call_args_list
        self.assertEqual(vision.args[3], frame)
        self.assertEqual(len(button.args), 3)
        self.assertIn("center x=500 and width=200", button.args[1])
        # Issue the actual model decision even if it differs from the scripted policy.
        self.assertEqual(step["action"], "turn_left")

    def test_no_command_on_invalid_grounding(self):
        for box in ([], [True, 1, 20, 30], [10, 2, 8, 100], [0, 0, 800, 1001]):
            with self.subTest(box=box), patch.object(policy, "chat", return_value={"box": box}) as chat:
                with self.assertRaises(ValueError):
                    policy.decide("qwen", policy.MODEL, b"frame")
                self.assertEqual(chat.call_count, 1)


class Remote(unittest.TestCase):
    def test_memory_turn_uses_target_bearing_and_stops_when_facing_it(self):
        pose = {"position_m": [1, 0, .34], "quaternion_wxyz": [1, 0, 0, 0]}
        target = {"target_id": "seen-box", "position_m": [1, 2, .24]}
        left = app.memory_turn(target, pose)
        self.assertEqual((left["action"], left["target_id"]), ("turn_left", "seen-box"))
        self.assertAlmostEqual(left["bearing_error_deg"], 90)
        pose["quaternion_wxyz"] = [math.sqrt(.5), 0, 0, math.sqrt(.5)]
        self.assertIsNone(app.memory_turn(target, pose))
        target["position_m"] = [3, 0, .24]
        self.assertEqual(app.memory_turn(target, pose)["action"], "turn_right")

    def test_failure_during_pulse_releases_lease(self):
        with patch.object(app, "post_remote", side_effect=[{"session": "lease"}, OSError("drive failed"),
                                                            {"released": True}]) as remote:
            with self.assertRaisesRegex(OSError, "drive failed"):
                app.pulse("forward")
        self.assertEqual(remote.call_args_list[-1].args, ("release", {"session": "lease", "sequence": 2}))

    def test_frame_requires_new_sequence_and_matching_jpeg(self):
        frame = b"jpeg fixture"
        sample = {"sequence": 1, "body": "base", "camera": "go2_front",
                  "frame_sha256": hashlib.sha256(frame).hexdigest()}
        new_sample = json.dumps({**sample, "sequence": 2}).encode()
        responses = [json.dumps(sample).encode(), new_sample, b"wrong JPEG", new_sample, frame]
        with patch.object(app, "read", side_effect=responses), patch.object(app.time, "sleep"):
            self.assertEqual(app.camera_frame(1), (2, frame))

    def test_camera_stalls_during_inference(self):
        controller = app.Controller()
        frames = [(2, b"decision frame"), TimeoutError("camera froze during inference")]
        with patch.object(app, "read", side_effect=[b'{"sequence":1}', b'{"sequence":3}']), \
                patch.object(app, "camera_frame", side_effect=frames) as camera, \
                patch.object(app, "decide", return_value={"action": "forward"}), \
                patch.object(app, "pulse") as pulse:
            controller.run("qwen", policy.MODEL)
        self.assertEqual([call.args for call in camera.call_args_list], [(1,), (3,)])
        pulse.assert_not_called()
        self.assertEqual(controller.status()["state"], "failed")

    def test_camera_fault_prevents_drive(self):
        controller = app.Controller()
        with patch.object(app, "read", return_value=b'{"sequence":1}'), \
                patch.object(app, "camera_frame", side_effect=TimeoutError("camera froze")), \
                patch.object(app, "pulse") as pulse:
            controller.run("scripted", None)
        pulse.assert_not_called()
        self.assertEqual(controller.status()["state"], "failed")
        self.assertEqual(controller.status()["error"], "camera froze")


if __name__ == "__main__":
    unittest.main()
