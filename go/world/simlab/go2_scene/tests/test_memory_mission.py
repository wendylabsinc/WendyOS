import hashlib
import json
import sqlite3
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

from go.world.simlab.go2_scene.memory_mission import recorded_target


class SurveyHandoff(unittest.TestCase):
    def setUp(self):
        work = tempfile.TemporaryDirectory()
        self.addCleanup(work.cleanup)
        self.root = Path(work.name)
        for name in ("capture", "recording", "semantic"):
            (self.root / name).mkdir()
        self.scene = self.root / "room.xml"
        self.scene.write_bytes(b"room fixture")
        room_id = hashlib.sha256(self.scene.read_bytes()).hexdigest()
        manifest = self.root / "capture/frames.json"
        manifest.write_text(json.dumps({"scene_sha256": room_id}))
        epoch = hashlib.sha256(manifest.read_bytes()).hexdigest()
        self.recall = self.root / "semantic/recall.json"
        self.recall.write_text(json.dumps(dict(room_id=room_id, epoch=epoch, target_id="object-a",
                                               position_m=[1, 2, .2], query="tan floor box")))
        (self.root / "recording/receipt.json").write_text(json.dumps(dict(capture_sha256=epoch, replay_verified=True)))
        with sqlite3.connect(self.root / "semantic/room.sqlite") as db:
            db.execute("CREATE TABLE room(room_id,epoch)")
            db.execute("INSERT INTO room VALUES (?,?)", (room_id, epoch))
            db.execute("CREATE TABLE objects(id,x,y,z,state)")
            db.execute("INSERT INTO objects VALUES ('object-a',1,2,.2,'last_seen')")

    def test_requires_memory_and_reconstructed_obstacle_in_same_survey(self):
        with patch("go.world.simlab.go2_scene.memory_mission.lookup_world_xy") as lookup:
            lookup.return_value = dict(matches_replay=True, state="occupied", replay_geom="cell_1_2")
            target, evidence = recorded_target(self.root, self.scene)
            self.assertEqual(target["target_id"], "object-a")
            self.assertEqual(evidence["lidar_lookup"], lookup.return_value)
            lookup.return_value = dict(matches_replay=True, state="unknown", replay_geom=None)
            with self.assertRaisesRegex(ValueError, "corroborate"):
                recorded_target(self.root, self.scene)

    def test_rejects_coordinates_changed_since_recall(self):
        recall = json.loads(self.recall.read_text())
        recall["position_m"][0] += 1
        self.recall.write_text(json.dumps(recall))
        with self.assertRaisesRegex(ValueError, "saved spatial memory"):
            recorded_target(self.root, self.scene)

    def test_rejects_another_scene_before_dispatch(self):
        self.scene.write_bytes(b"another room")
        with self.assertRaisesRegex(ValueError, "same survey and room"):
            recorded_target(self.root, self.scene)
