import subprocess
import unittest
from copy import deepcopy
from unittest.mock import patch

from go.world.simlab.go2_scene.approach_trial import app_request, model_chose_steps


class ModelEvidence(unittest.TestCase):
    def setUp(self):
        self.step = {"box": [30, 40, 70, 80], "action": "forward", "frame_sha256": "camera"}
        self.grounding = {"model": "qwen", "done": True, "frame_sha256": "camera",
                          "content": '{"box":[30,40,70,80]}'}
        self.decision = {"model": "qwen", "done": True, "frame_sha256": None,
                         "content": '{"action":"forward","reason":"target is centered"}'}

    def test_matches_the_frame_grounding_and_issued_button(self):
        self.assertTrue(model_chose_steps([self.grounding, self.decision], [self.step], "qwen"))

    def test_rejects_mismatched_or_incomplete_calls(self):
        for turn, key, value in [(0, "content", '{"box":[]}'), (0, "frame_sha256", "old"),
                                 (1, "content", '{"action":"stop"}'), (1, "content", "bad json"),
                                 (0, "model", "other"), (1, "done", False)]:
            with self.subTest(turn=turn, key=key):
                calls = deepcopy([self.grounding, self.decision])
                calls[turn][key] = value
                self.assertFalse(model_chose_steps(calls, [self.step], "qwen"))
        self.assertFalse(model_chose_steps([self.grounding], [self.step], "qwen"))
        self.assertFalse(model_chose_steps([], [], "qwen"))


class AppRequests(unittest.TestCase):
    @patch("go.world.simlab.go2_scene.approach_trial.time.sleep")
    @patch("go.world.simlab.go2_scene.approach_trial.subprocess.run")
    def test_retries_status_after_timeout_without_attaching_stdin(self, run, _sleep):
        run.side_effect = [subprocess.TimeoutExpired("docker", 6),
                           subprocess.CompletedProcess([], 0, '{"state":"stopped"}', "")]
        self.assertEqual(app_request("go2", "status"), {"state": "stopped"})
        self.assertEqual(run.call_count, 2)
        self.assertNotIn("-i", run.call_args.args[0])
        self.assertEqual(run.call_args.kwargs["stdin"], subprocess.DEVNULL)

    @patch("go.world.simlab.go2_scene.approach_trial.subprocess.run")
    def test_lost_start_response_does_not_start_new_trial(self, run):
        run.side_effect = subprocess.TimeoutExpired("docker", 6)
        with self.assertRaises(RuntimeError):
            app_request("go2", "start", {"policy": "qwen"})
        run.assert_called_once()
