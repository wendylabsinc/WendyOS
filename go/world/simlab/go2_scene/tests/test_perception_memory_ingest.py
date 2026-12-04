import sqlite3
import tempfile
import unittest
from contextlib import closing
from pathlib import Path

import numpy as np
from PIL import Image

from go.world.simlab.go2_scene.memory_correction import correct_poses
from go.world.simlab.go2_scene.spatial_memory import RoomMemory


class IngestTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.db = self.root / "room.sqlite"
        Image.fromarray(np.zeros((4, 4, 3), dtype=np.uint8)).save(self.root / "front.png")
        np.save(self.root / "depth.npy", np.full((4, 4), 2, dtype=np.float32))
        self.source = {
            "id": "front-0",
            "time_s": 0,
            "camera": "front",
            "rgb": "front.png",
            "depth": "depth.npy",
            "intrinsics": {"fx": 10, "fy": 10, "width": 4, "height": 4, "cx": 1.5, "cy": 1.5},
            "world_from_camera": np.eye(4).tolist(),
        }

    def test_retry_checks_media_and_room_binding(self):
        with RoomMemory(self.db, "office", "route-A") as memory:
            self.assertTrue(memory.ingest(self.root, self.root, self.source, []))
            self.assertFalse(memory.ingest(self.root, self.root, self.source, []))
            np.save(self.root / "depth.npy", np.ones((4, 4), dtype=np.float32))
            with self.assertRaisesRegex(ValueError, "conflict"):
                memory.ingest(self.root, self.root, self.source, [])
        for room, epoch in [("office", "route-B"), ("warehouse", "route-A")]:
            with (
                self.subTest(room=room, epoch=epoch),
                self.assertRaisesRegex(ValueError, "room|epoch"),
                RoomMemory(self.db, room, epoch),
            ):
                pass

    def test_rejected_sample_does_not_consume_id_or_advance_clock(self):
        with RoomMemory(self.db, "office", "route-A") as memory:
            later = dict(self.source, time_s=1)
            memory.ingest(self.root, self.root, later, [])
            with self.assertRaisesRegex(ValueError, "order"):
                memory.ingest(self.root, self.root, dict(self.source, id="front-1"), [])
            good = dict(later, id="front-1", time_s=2)
            bad = dict(good, intrinsics=dict(good["intrinsics"], width=1))
            with self.assertRaises(ValueError):
                memory.ingest(self.root, self.root, bad, [])
            self.assertTrue(memory.ingest(self.root, self.root, good, []))
            with closing(sqlite3.connect(self.db)) as db:
                self.assertEqual(db.execute("SELECT count(*) FROM journal").fetchone()[0], 2)

    def test_correction_requires_registration_refresh_for_new_frames(self):
        with RoomMemory(self.db, "office", "route-A") as writer:
            writer.ingest(self.root, self.root, self.source, [])
            correct_poses(
                self.db,
                room_id="office",
                epoch="route-A",
                revision=1,
                poses={self.source["id"]: self.source["world_from_camera"]},
            )
            self.assertFalse(writer.ingest(self.root, self.root, self.source, []))
            next_frame = dict(self.source, id="front-1", time_s=1)
            with self.assertRaisesRegex(ValueError, "revision"):
                writer.ingest(self.root, self.root, next_frame, [])
        with RoomMemory(self.db, "office", "route-A") as refreshed:
            self.assertTrue(refreshed.ingest(self.root, self.root, next_frame, []))
