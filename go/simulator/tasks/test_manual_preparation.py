"""Exercise the full episode start boundary with fake transport, without motion."""

import json
import math
from pathlib import Path
import threading
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import numpy as np
import localize_episode


class ManualPreparationTests(unittest.TestCase):
    def exercise(self, mode="fresh", placement="manual", strategy="explore", floor=True):
        room = dict(name="fixture", archive="fixture", revision="revision", step=.2,
                    cells=[[0, 0]], boxes=[], floors=[[[ -5, -5], [5, -5], [5, 5]], [[-5, -5], [5, 5], [-5, 5]]] if floor else [])
        config = localize_episode.options(room, dict(placement="manual", cell=[0, 0], heading_deg=75,
                                                    backend="native", strategy=strategy))
        config["placement"] = placement
        data = SimpleNamespace(time=0., qpos=np.zeros(7))
        commands, sent, processes = [], [], []
        sim = SimpleNamespace(data=data, model=object(), owner=None, epoch=9, mode="standing",
                              locomotion_profile="stock", command=np.zeros(3), applied_command=np.zeros(3))

        def arm():
            sim.owner = "test lease"
            return sim.owner

        sim.arm = arm
        sim.release = lambda token: setattr(sim, "owner", None)
        sim.set_locomotion_profile = lambda profile: setattr(sim, "locomotion_profile", profile)
        sim.locomotion_provenance = lambda: {}
        sim.command_velocity = lambda *values: commands.append(tuple(values[:3]))
        sim._require_owner = lambda token: None
        sim.yaw = lambda: math.radians(75)
        runtime = SimpleNamespace(sim=sim, reset=lambda: setattr(data, "time", 0.),
                                  lock=threading.RLock(), observation_lock=threading.RLock())

        class Cancel:
            def is_set(self):
                return False
            def wait(self, _):
                data.time += .6
                return False

        class Pipe:
            calls = 0
            def send(self, value):
                sent.append(value)
            def poll(self):
                return True
            def close(self):
                pass
            def recv(self):
                self.calls += 1
                if mode == "premature-command":
                    return {"command": {"id": 1, "kind": "move", "forward": .32, "yaw": 0., "lease_ms": 500}}
                if mode in ("fresh", "blocked") and self.calls > 2:
                    return {"error": "fixture complete"}
                observed = 100 + data.time - .02
                if mode == "stale":
                    observed = 99.
                elif mode == "duplicate":
                    observed = 100.58
                elif mode == "future":
                    observed += .2
                return {"readiness": {"matching_ready": mode != "no-surfaces", "measurements_ready": True, "full_scan": mode != "blocked",
                                      "discovery": mode != "blocked", "reason": "fixture readiness"},
                        "observed_at": observed}

        class Process:
            pid = None
            alive = False
            def __init__(self, **kwargs):
                self.arguments = kwargs["args"]
                processes.append(self)
            def start(self):
                self.pid, self.alive = 123, True
            def is_alive(self):
                return self.alive
            def join(self, **_):
                self.alive = False

        pipe = Pipe()
        context = SimpleNamespace(Pipe=lambda: (pipe, SimpleNamespace(close=lambda: None)), Process=Process)
        bench = SimpleNamespace(room=room, runtime=runtime, lock=threading.RLock(), cancel=Cancel(), restore=lambda: None)
        attempt = {"number": 1, "cell": [0, 0], "heading_deg": 75}
        record = {"id": "fixture", "preparation": {"placement": placement, "ready": False, "attempts": [attempt]}}
        modules = {"native_search": SimpleNamespace(matcher_process=object()),
                   "room_lidar": SimpleNamespace(PATTERN="fixture"),
                   "sensor_noise": SimpleNamespace(SensorNoise=lambda *args: SimpleNamespace(manifest={}))}
        error = None
        with (patch.dict("sys.modules", modules), patch.object(localize_episode.multiprocessing, "get_context", return_value=context),
              patch.object(localize_episode.mujoco, "mj_forward"), patch.object(localize_episode, "publish_result"),
              patch.object(Path, "read_text", return_value=json.dumps({"native": {"revision": "fixture"}})),
              patch.object(localize_episode.time, "time", side_effect=lambda: 100 + data.time),
              patch.object(localize_episode.time, "monotonic", side_effect=lambda: 1000 + data.time)):
            try:
                localize_episode.run_placed(bench, record, config, attempt)
            except ValueError as exc:
                error = exc
        return record, attempt, sent, commands, processes, sim, error

    def test_manual_and_auto_start_only_after_two_fresh_checks_and_settling(self):
        for placement in ("manual", "auto"):
            with self.subTest(placement=placement):
                record, attempt, sent, commands, processes, sim, error = self.exercise(placement=placement)
                self.assertEqual(str(error), "fixture complete")
                self.assertTrue(processes[0].arguments[1]["prepare_start"])
                self.assertEqual(sum(value == {"start": True} for value in sent), 1)
                self.assertTrue(record["preparation"]["ready"])
                self.assertGreaterEqual(attempt["setup_sim_s"], 1.)
                self.assertEqual(commands, [(0., 0., 0.)])
                self.assertAlmostEqual(sim.data.qpos[3], math.cos(math.radians(75) / 2))
                self.assertIsNone(sim.owner)

    def test_stale_repeated_future_and_missing_surfaces_never_start(self):
        for mode in ("stale", "duplicate", "future", "no-surfaces"):
            with self.subTest(mode=mode):
                record, _, sent, commands, _, sim, error = self.exercise(mode=mode)
                self.assertIsInstance(error, localize_episode.PreparationError)
                self.assertNotIn({"start": True}, sent)
                self.assertFalse(record["preparation"]["ready"])
                self.assertEqual(commands, [(0., 0., 0.)])
                self.assertIsNone(sim.owner)

    def test_blocked_motion_can_start_standard_matching_without_moving(self):
        record, attempt, sent, commands, _, sim, error = self.exercise(mode="blocked")
        self.assertEqual(str(error), "fixture complete")
        self.assertTrue(record["preparation"]["ready"])
        self.assertFalse(attempt["check"]["discovery"])
        self.assertFalse(attempt["check"]["full_scan"])
        self.assertEqual(sent.count({"start": True}), 1)
        self.assertEqual(commands, [(0., 0., 0.)])
        self.assertIsNone(sim.owner)

    def test_preparation_rejects_nonzero_command_before_start(self):
        _, _, sent, commands, _, _, error = self.exercise(mode="premature-command")
        self.assertIn("before starting-position verification", str(error))
        self.assertNotIn({"start": True}, sent)
        self.assertEqual(commands, [(0., 0., 0.)])

    def test_invalid_manual_floor_is_rejected_before_arming(self):
        _, _, sent, commands, processes, sim, error = self.exercise(floor=False)
        self.assertIsInstance(error, localize_episode.PreparationError)
        self.assertIn("mapped floor", str(error))
        self.assertEqual(commands, [])
        self.assertEqual(processes, [])
        self.assertEqual(sent, [])
        self.assertIsNone(sim.owner)


if __name__ == "__main__":
    unittest.main()
