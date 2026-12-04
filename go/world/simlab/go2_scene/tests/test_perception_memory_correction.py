"""Loop-closure acceptance using independent RGB-D views of two MuJoCo shelves."""

import sqlite3
import tempfile
import unittest
from contextlib import closing
from pathlib import Path

import numpy as np

from go.world.simlab.go2_scene.memory_correction import correct_poses, current_revision
from go.world.simlab.go2_scene.perception_trial import run_trial
from go.world.simlab.go2_scene.spatial_memory import RoomMemory
from go.world.simlab.go2_scene.tests.test_perception_spatial_memory import (
    RedToolboxDetector,
    shelf_capture,
)


class MemoryCorrectionTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.sources = shelf_capture(self.root)[:2]
        self.trial = self.root / "trial"
        report = run_trial(self.root, self.trial, RedToolboxDetector(), ["toolbox"])
        self.observations = [frame["observations"] for frame in report["frames"][:2]]
        self.database = self.root / "drift.sqlite"
        self.clean = self.root / "clean.sqlite"
        angle = 0.22
        self.error = np.array(
            [
                [np.cos(angle), -np.sin(angle), 0, 1.6],
                [np.sin(angle), np.cos(angle), 0, 0.2],
                [0, 0, 1, 0.1],
                [0, 0, 0, 1],
            ]
        )

    def ingest(self, database, errors):
        with RoomMemory(database, "workshop", "session-A") as room:
            for source, observations, error in zip(
                self.sources, self.observations, errors, strict=True
            ):
                if error is not None:
                    source = dict(
                        source, world_from_camera=(error @ source["world_from_camera"]).tolist()
                    )
                    observations = [
                        dict(obs, position_m=(error @ [*obs["position_m"], 1])[:3].tolist())
                        for obs in observations
                    ]
                room.ingest(self.root, self.trial, source, observations)

    def correct(self, revision, poses, room="workshop", epoch="session-A"):
        return correct_poses(self.database, room_id=room, epoch=epoch, revision=revision, poses=poses)

    def rows(self, database, query):
        with closing(sqlite3.connect(database)) as db:
            return db.execute(query).fetchall()

    def voxels(self, database):
        return self.rows(database, "SELECT x,y,z,occupied FROM voxels ORDER BY x,y,z")

    def assert_matches_clean(self):
        self.assertEqual(self.voxels(self.database), self.voxels(self.clean))
        for query in (
            "SELECT id,label,state,first_seen_s,last_seen_s FROM objects ORDER BY id",
            "SELECT frame,ordinal,object_id FROM sightings ORDER BY frame,ordinal",
        ):
            self.assertEqual(self.rows(self.database, query), self.rows(self.clean, query))
        for query in (
            "SELECT x,y,z FROM objects ORDER BY id",
            (
                "SELECT json_extract(observation,'$.position_m[0]'),json_extract(observation,'$.position_m[1]'),"
                "json_extract(observation,'$.position_m[2]') FROM sightings ORDER BY frame,ordinal"
            ),
        ):
            np.testing.assert_allclose(
                self.rows(self.database, query), self.rows(self.clean, query), atol=1e-8
            )

    def test_correct_revisit_removes_shifted_shelf_and_preserves_sighting_history(self):
        self.ingest(self.clean, [None, None])
        self.ingest(self.database, [None, self.error])

        def occupied(db):
            return {row[:3] for row in self.voxels(db) if row[3]}

        ghosts = occupied(self.database) - occupied(self.clean)
        self.assertGreater(len(ghosts), 100)
        # A correction must work after the capture and trial assets are archived elsewhere.
        for folder in ("rgb", "depth", "trial"):
            (self.root / folder).rename(self.root / ("archived-" + folder))
        frame = self.sources[1]
        poses = {frame["id"]: frame["world_from_camera"]}
        self.assertTrue(self.correct(1, poses))
        self.assert_matches_clean()
        self.assertFalse(self.correct(1, poses))
        self.assert_matches_clean()

    def test_revisions_are_cumulative_and_scoped_to_room_epoch(self):
        self.ingest(self.clean, [None, None])
        self.ingest(self.database, [self.error, self.error])
        first, second = ({source["id"]: source["world_from_camera"]} for source in self.sources)
        for room, epoch in (("other", "session-A"), ("workshop", "session-B")):
            with self.assertRaises(ValueError):
                self.correct(1, first, room, epoch)
        original = self.voxels(self.database)
        for bad in ({"unknown": self.sources[0]["world_from_camera"]}, {self.sources[1]["id"]: [[0]]}):
            with self.assertRaises(ValueError):
                self.correct(1, bad)
            self.assertEqual(self.voxels(self.database), original)
            with closing(sqlite3.connect(self.database)) as db:
                self.assertEqual(current_revision(db), 0)
        self.assertTrue(self.correct(1, first))
        partial = self.voxels(self.database)
        self.assertNotEqual(partial, self.voxels(self.clean))
        for revision in (1, 3):
            with self.assertRaises(ValueError):
                self.correct(revision, second)
        self.assertEqual(self.voxels(self.database), partial)
        self.assertTrue(self.correct(2, second))
        self.assert_matches_clean()
        with self.assertRaises(ValueError):
            self.correct(1, first)
        with closing(sqlite3.connect(self.database)) as db:
            self.assertEqual(current_revision(db), 2)

    def test_partial_journal_cannot_discard_unrebuildable_frames(self):
        self.ingest(self.database, [None, self.error])
        first, second = self.sources
        with closing(sqlite3.connect(self.database)) as db, db:
            db.execute("DELETE FROM journal WHERE id=?", (first["id"],))
        before = self.voxels(self.database)
        with self.assertRaisesRegex(ValueError, "journal"):
            self.correct(1, {second["id"]: second["world_from_camera"]})
        self.assertEqual(self.voxels(self.database), before)
        self.assertEqual(self.rows(self.database, "SELECT count(*) FROM frames"), [(2,)])
