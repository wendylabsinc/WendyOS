"""Exercise live publication and a restarted detector against uninterrupted replay."""

import json
import sqlite3
import tempfile
import unittest
from contextlib import closing
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

import mujoco

from go.world.simlab.go2_scene import live_memory
from go.world.simlab.go2_scene.perception_trial import run_trial
from go.world.simlab.go2_scene.spatial_memory import replay
from go.world.simlab.go2_scene.tests.test_perception_spatial_memory import (
    RedToolboxDetector,
)


class ReversedDetector(RedToolboxDetector):
    def infer(self, rgb, labels, threshold):
        return super().infer(rgb, labels, threshold)[::-1]


def read_map(database):
    with closing(sqlite3.connect(database)) as db:
        objects = db.execute(
            "SELECT id,label,x,y,z,state,score,r,g,b,first_seen_s,last_seen_s FROM objects ORDER BY id"
        ).fetchall()
        history = []
        for frame, oid, encoded in db.execute("SELECT frame,object_id,observation FROM sightings"):
            obs = json.loads(encoded)
            history.append((frame, oid, tuple(obs["position_m"]), obs["score"]))
        voxels = db.execute("SELECT * FROM voxels ORDER BY x,y,z").fetchall()
    return objects, sorted(history), voxels


class LiveMemoryTests(unittest.TestCase):
    def test_commit_before_next_render_and_resume_after_detector_restart(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            scene = root / "scene.xml"
            scene.write_text("""
              <mujoco>
                <option timestep="0.01"/>
                <visual><headlight ambient="1 1 1" diffuse="0 0 0" specular="0 0 0"/></visual>
                <worldbody>
                  <camera name="front" pos="0 0 1.4" xyaxes="1 0 0 0 0 1" fovy="56"/>
                  <geom type="box" size="3 .05 2" pos="0 4.05 1.4"/>
                  <geom type="box" size=".25 .08 .16" pos="0 2.08 .8" rgba=".86 .08 .12 1"/>
                  <geom type="box" size=".25 .08 .16" pos="0 2.08 1.9" rgba=".86 .08 .12 1"/>
                </worldbody>
              </mujoco>""")
            (root / "policy").mkdir()
            (root / "policy/policy.onnx").write_bytes(b"stationary test fixture")
            out = root / "stream"
            database = out / "room.sqlite"

            def setup(path):
                model = mujoco.MjModel.from_xml_path(str(path))
                data = mujoco.MjData(model)
                mujoco.mj_forward(model, data)
                return SimpleNamespace(model=model, data=data), None

            def advance(sim, _):
                mujoco.mj_step(sim.model, sim.data)

            def produce(models, duration):
                return live_memory.run_live(
                    scene,
                    out,
                    models,
                    ["toolbox"],
                    duration_s=duration,
                    interval_s=0.1,
                    width=160,
                    height=128,
                    cameras=("front",),
                )

            with (
                patch.object(live_memory, "make_sim", setup),
                patch.object(live_memory, "step", advance),
            ):
                with closing(produce(RedToolboxDetector(), 0.1)) as stream:
                    self.assertTrue(next(stream)[1])
                    objects, history, voxels = read_map(database)
                    self.assertEqual(len(objects), 2)
                    self.assertEqual(len(history), 2)
                    self.assertTrue(voxels)
                    self.assertTrue(next(stream)[1])
                before = read_map(database)
                with closing(produce(ReversedDetector(), 0.3)) as stream:
                    self.assertFalse(next(stream)[1])
                    self.assertFalse(next(stream)[1])
                    self.assertEqual(read_map(database), before)
                    self.assertEqual([added for _, added in stream], [True, True])

            # Batch perception sees the same RGB-D in its original detection order.
            packets = sorted(out.glob("frames/*/packet.json"))
            frames = [json.loads(p.read_text())["source"] for p in packets]
            initial = json.loads(packets[0].read_text())["observations"]
            resumed = json.loads(packets[2].read_text())["observations"]
            self.assertGreater(initial[0]["position_m"][2], resumed[0]["position_m"][2])
            self.assertEqual(initial[0]["object_id"], resumed[0]["object_id"])
            self.assertFalse((out / "frames.json").exists())
            (out / "frames.json").write_text(
                json.dumps(
                    {
                        "version": 1,
                        "world_frame": "MuJoCo room, metres, +Z up",
                        "frames": frames,
                    }
                )
            )
            trial = root / "batch"
            run_trial(out, trial, RedToolboxDetector(), ["toolbox"])
            other = root / "batch.sqlite"
            self.assertEqual(replay(out, trial, other), 4)
            self.assertEqual(read_map(database), read_map(other))
