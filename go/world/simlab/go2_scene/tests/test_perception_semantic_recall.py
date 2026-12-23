import json
import sqlite3
import tempfile
import unittest
from pathlib import Path

from go.world.simlab.go2_scene.semantic_recall import recall_floor_box
from go.world.simlab.go2_scene.spatial_memory import SCHEMA


class FloorBoxMemoryTests(unittest.TestCase):
    def test_low_shelf_requires_distinguishing_evidence_at_floor(self):
        with tempfile.TemporaryDirectory() as temp:
            database = Path(temp) / "room.sqlite"
            with sqlite3.connect(database) as db:
                db.executescript(SCHEMA)
                for fid in ("a", "b"):
                    db.execute("INSERT INTO frames VALUES (?,?,?)", (fid, "go2_front", float(fid == "b")))
                for index, (name, bottom) in enumerate([("floor", .03), ("shelf", .26)]):
                    samples = [[2, 1, bottom + d] for d in (0, .02, .04, .12, .20)]
                    db.execute("""INSERT INTO objects VALUES (
                        ?, 'box', 2, 1, .32, 'last_seen', .78, 162, 117, 84, 0, 1, .1, 'b.png', ?
                    )""", (name, json.dumps(samples)))
                    for fid in ("a", "b"):
                        db.execute("INSERT INTO sightings VALUES (?,?,?,?)", (fid, index, name, "{}"))
            result = recall_floor_box(database)
            self.assertEqual((result["target_id"], result["sightings"]), ("floor", 2))
            with sqlite3.connect(database) as db:
                db.execute("UPDATE objects SET state='cleared' WHERE id='floor'")
            with self.assertRaisesRegex(ValueError, "found 0"):
                recall_floor_box(database)
