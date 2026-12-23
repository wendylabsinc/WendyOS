"""Opt-in headless Go2 integration checks using pinned WendyOS assets.

Set GO2_SIM_ROOT to WendyOS go/simulator/go2 and GO2_TEST_ASSETS to its verified
asset directory. No ROS graph or physical robot endpoint is used.
"""
import json
import os
import sys
import threading
from pathlib import Path
from types import SimpleNamespace
import unittest
from unittest.mock import patch

ROOT = os.environ.get("GO2_SIM_ROOT")
ASSETS = os.environ.get("GO2_TEST_ASSETS")


@unittest.skipUnless(ROOT and ASSETS, "Set GO2_SIM_ROOT and GO2_TEST_ASSETS for physics tests")
class Go2PhysicsTests(unittest.TestCase):
    def test_traversal_scoring_closed_refusal_and_stop(self):
        sys.path.insert(0,str(Path(ROOT).resolve()))
        from go2_room_robot import RoomRobot
        from go2_sim.runtime import Runtime
        from doorway_benchmark import scenario
        from doorway_episode import run
        from functools import partial
        factory = partial(RoomRobot,assets=Path(ASSETS).resolve())
        sim = factory(dict(version=1,profile="go2",geoms=[]))
        rt = Runtime(render=False,ros=False,simulation=sim)
        bench = SimpleNamespace(runtime=rt,lock=threading.RLock(),cancel=threading.Event(),recording=None)
        rt.start()
        rt.ros_commands = SimpleNamespace(revoke=lambda:None)
        try:
            with patch("go2_room_robot.RoomRobot",factory):
                for name, profile in (("open-080", "handoff"), ("open-080", "smooth"), ("closed", "smooth")):
                    with self.subTest(name=name, profile=profile):
                        record = {}
                        result = run(bench,record,dict(scenario(name), motion_profile=profile))
                        print(json.dumps({"scenario": name, "profile": profile, "elapsed_wall_s": sum(a.get("elapsed_wall_s",0) for a in record["actions"]), **result, "actions": len(record["actions"]), "final_pose": record.get("final_pose")}), flush=True)
                        self.assertIs(rt.sim,sim)
                        self.assertIsNone(sim.owner)
                        if name == "open-080":
                            # This is a benchmark, not an assertion of gait reliability.
                            # Failures must remain scored failures with a cause.
                            self.assertLessEqual(len(record["actions"]),40)
                            if result["success"]:
                                self.assertTrue(result["arrived"])
                                self.assertFalse(record["collision"])
                                self.assertGreater(record["final_pose"]["x"],1.65)
                            else:
                                self.assertFalse(result["arrived"])
                                self.assertTrue(record.get("error") or record.get("refusal") or len(record["actions"])==40)
                        else:
                            self.assertTrue(result["success"],record)
                            self.assertEqual(record["actions"],[])
                bench.cancel.set()
                stopped = run(bench,{},scenario("open-080"))
                self.assertFalse(stopped["success"])
                self.assertIn("Release control",stopped["error"])
                self.assertIs(rt.sim,sim)
                self.assertIsNone(sim.owner)
        finally:
            rt.ros_commands = None
            rt.close()


if __name__ == "__main__":unittest.main()
