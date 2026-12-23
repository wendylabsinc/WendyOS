"""Replay two shelf heights, an occluder and a cleared shelf through the SimLab contracts."""

import hashlib
import json
import sqlite3
import sys
import tempfile
import unittest
from contextlib import closing
from pathlib import Path

import mujoco
import numpy as np

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from perception_capture import save_frame

from go.world.simlab.go2_scene.perception_models import Detection
from go.world.simlab.go2_scene.perception_trial import run_trial
from go.world.simlab.go2_scene.spatial_memory import RoomMemory, replay


class RedToolboxDetector:
    def __init__(self):
        self.provenance = {"detector": "test-red-pixels"}

    def infer(self, rgb, labels, threshold):
        red = (rgb[:, :, 0] > 180) & (rgb[:, :, 1] < 50)
        # Split connected horizontal bands in the image. Only RGB enters this double.
        bands = np.flatnonzero(np.diff(np.pad(red.any(axis=1).astype(int), 1)))
        out = []
        for top, bottom in bands.reshape(-1, 2):
            mask = red.copy()
            mask[:top] = mask[bottom:] = False
            cols = np.where(mask)[1]
            out.append(Detection("toolbox", 0.86, (cols.min(), top, cols.max() + 1, bottom), mask))
        return out


def shelf_capture(root):
    model = mujoco.MjModel.from_xml_string("""
    <mujoco>
      <visual><headlight ambient="1 1 1" diffuse="0 0 0" specular="0 0 0"/></visual>
      <worldbody>
        <camera name="front" pos="0 0 1.4" xyaxes="1 0 0 0 0 1" fovy="56"/>
        <geom type="box" size="3 .05 2" pos="0 4.05 1.4"/>
        <geom name="lower" type="box" size=".25 .08 .16" pos="0 2.08 .8" rgba=".86 .08 .12 1"/>
        <geom type="box" size=".25 .08 .16" pos="0 2.08 1.9" rgba=".86 .08 .12 1"/>
        <geom type="box" size="1.45 .35 .03" pos=".45 2.25 .61"/>
        <geom type="box" size=".4 .35 .03" pos="0 2.25 1.71"/>
        <geom name="panel" type="box" size=".3 .03 .23" pos="-4 1 1.1"/>
      </worldbody>
    </mujoco>""")
    data = mujoco.MjData(model)
    for directory in ("rgb", "depth"):
        (root / directory).mkdir()
    frames = []
    with mujoco.Renderer(model, height=128, width=160) as renderer:
        for n, camera_x in enumerate((0, 0.15, 0, 0)):
            model.cam_pos[0, 0] = camera_x
            model.geom_pos[model.geom("panel").id, 0] = 0 if n == 2 else -4
            model.geom_pos[model.geom("lower").id, 0] = 1.1 if n == 3 else 0
            data.time = n
            mujoco.mj_forward(model, data)
            frames.append(save_frame(model, data, renderer, "front", n, root, None))
    (root / "frames.json").write_text(
        json.dumps({"version": 1, "world_frame": "MuJoCo room, metres, +Z up", "frames": frames})
    )
    return frames


class MemoryReplayTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.frames = shelf_capture(self.root)
        self.trial = self.root / "trial"
        run_trial(self.root, self.trial, RedToolboxDetector(), ["toolbox"])
        self.db = self.root / "map.sqlite"

    def objects(self):
        with closing(sqlite3.connect(self.db)) as db:
            return db.execute(
                "SELECT id,x,y,z,state,score,r,g,b,last_seen_s FROM objects ORDER BY z,x"
            ).fetchall()

    def replay(self, limit=None):
        return replay(self.root, self.trial, self.db, limit=limit)

    def test_shelf_identity_visibility_geometry_and_restart(self):
        self.assertEqual(self.replay(1), 1)
        lower, upper = self.objects()
        np.testing.assert_allclose(lower[1:4], [0, 2, 0.8], atol=0.04)
        np.testing.assert_allclose(upper[1:4], [0, 2, 1.9], atol=0.04)
        self.assertEqual((lower[4], lower[5], lower[-1]), ("last_seen", 0.86, 0))
        self.assertGreater(lower[6], 180)
        self.assertLess(max(lower[7:9]), 50)
        self.assertNotEqual(lower[0], upper[0])
        self.assertEqual(self.replay(3), 2)
        hidden, seen = self.objects()
        self.assertEqual((hidden[0], hidden[4], hidden[-1]), (lower[0], "last_seen", 1))
        self.assertEqual((seen[0], seen[-1]), (upper[0], 2))
        self.assertEqual(self.replay(), 1)
        objects = self.objects()
        old = next(row for row in objects if row[0] == lower[0])
        self.assertEqual((old[4], old[-1]), ("cleared", 1))
        moved = next(row for row in objects if row[0] not in (lower[0], upper[0]))
        np.testing.assert_allclose(moved[1:4], [1.1, 2, 0.8], atol=0.04)
        with closing(sqlite3.connect(self.db)) as db:

            def cell(x, y, z):
                return db.execute(
                    "SELECT occupied FROM voxels WHERE x=? AND y=? AND z=?", (x, y, z)
                ).fetchone()

            self.assertEqual(cell(1, int(np.floor(lower[2] * 10)), 8), (0,))
            self.assertEqual(cell(11, int(np.floor(moved[2] * 10)), 8), (1,))
            self.assertIsNone(cell(-900, 0, 0))
        self.assertEqual(self.replay(), 0)
        self.assertEqual(self.objects(), objects)

    def test_wrong_capture_and_failed_frame_do_not_advance_memory(self):
        self.replay(1)
        before = self.objects()
        depth = self.root / self.frames[1]["depth"]
        good = depth.read_bytes()
        np.save(depth, np.ones((1, 1)))
        with self.assertRaises(ValueError):
            self.replay()
        self.assertEqual(self.objects(), before)
        depth.write_bytes(good)
        self.assertEqual(self.replay(), 3)
        manifest = self.root / "frames.json"
        manifest.write_bytes(manifest.read_bytes() + b" ")
        with self.assertRaisesRegex(ValueError, "capture"):
            self.replay()

    def test_duplicate_frame_ids_are_rejected_before_replay(self):
        capture = self.root / "frames.json"
        trial = self.trial / "observations.json"
        recording, report = json.loads(capture.read_text()), json.loads(trial.read_text())
        recording["frames"][2]["id"] = recording["frames"][1]["id"]
        report["frames"][2]["id"] = report["frames"][1]["id"]
        capture.write_text(json.dumps(recording))
        report["capture_sha256"] = hashlib.sha256(capture.read_bytes()).hexdigest()
        trial.write_text(json.dumps(report))
        with self.assertRaisesRegex(ValueError, "frame"):
            self.replay()
        self.assertFalse(self.db.exists())

    def test_image_only_revisit_cannot_clear_or_create_instances(self):
        capture = self.root / "frames.json"
        recording = json.loads(capture.read_text())
        recording["frames"][3]["depth"] = None
        capture.write_text(json.dumps(recording))
        trial = self.root / "image-only"
        run_trial(self.root, trial, RedToolboxDetector(), ["toolbox"])
        replay(self.root, trial, self.db, limit=3)
        before = self.objects()
        replay(self.root, trial, self.db)
        self.assertEqual(self.objects(), before)
        with closing(sqlite3.connect(self.db)) as db:
            (count,) = db.execute(
                "SELECT count(*) FROM sightings WHERE object_id IS NULL AND frame=?",
                (self.frames[3]["id"],),
            ).fetchone()
            self.assertEqual(count, 2)

    def test_resume_prejournal_map_without_changing_existing_room_ids(self):
        self.replay(1)
        with closing(sqlite3.connect(self.db)) as db, db:
            for table in ("room", "journal", "birth_ids", "identity_appearance"):
                db.execute(f"DROP TABLE {table}")
            db.execute("UPDATE objects SET id='original-' || id")
            db.execute("UPDATE sightings SET object_id='original-' || object_id")
        old_ids = [row[0] for row in self.objects()]
        self.assertEqual(self.replay(2), 1)
        self.assertEqual([row[0] for row in self.objects()], old_ids)
        self.assertEqual([row[-1] for row in self.objects()], [1, 1])

    def test_redelivery_after_detector_reorders_instances(self):
        frame = self.frames[0]
        obs = json.loads((self.trial / "observations.json").read_text())["frames"][0]["observations"]
        with RoomMemory(self.db, "shop", "epoch") as memory:
            self.assertTrue(memory.ingest(self.root, self.trial, frame, obs))
        before = self.objects()
        retry = [
            dict(item, object_id=f"restarted-{i}", candidate_ids=[])
            for i, item in enumerate(reversed(obs))
        ]
        with RoomMemory(self.db, "shop", "epoch") as restarted:
            self.assertFalse(restarted.ingest(self.root, self.trial, frame, retry))
        self.assertEqual(self.objects(), before)
