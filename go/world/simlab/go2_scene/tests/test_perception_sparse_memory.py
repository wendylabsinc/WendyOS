"""Replay registered LiDAR and interpolated poses through the ordinary SQLite entry point."""

from contextlib import closing
import hashlib
import json
from pathlib import Path
import shutil
import sqlite3
import tempfile
import unittest

import numpy as np
from PIL import Image

from go.world.simlab.go2_scene.memory_correction import correct_poses
from go.world.simlab.go2_scene.memory_packet import load_packet
from go.world.simlab.go2_scene.spatial_memory import replay


def digest(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()


class SparseMemoryTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.trial = self.root / "trial"
        self.trial.mkdir()
        self.db = self.root / "map.sqlite"
        n = 11
        pose = np.eye(4)
        oracle = np.eye(4)
        oracle[0, 3] = 50
        k = dict(width=n, height=n, fx=10., fy=10., cx=5., cy=5.)
        Image.new("RGB", (n, n), (220, 30, 30)).save(self.root / "rgb.png")
        Image.new("1", (n, n), 1).save(self.trial / "mask.png")
        sources, frames = [], []
        for i in (0, 1):
            source = dict(id=str(i), time_s=float(i), camera="go2_front", rgb="rgb.png",
                          rgb_sha256=digest(self.root / "rgb.png"), intrinsics=k,
                          world_from_camera=oracle.tolist(), depth="unreadable-oracle.npy",
                          depth_sha256="0" * 64)
            sources.append(source)
            ranges = np.full((n, n), 4, dtype=np.float32)
            if i == 0:
                ranges.fill(0)
                ranges[4:7, 4:7] = 2
            path = self.trial / f"registered-{i}.npy"
            np.save(path, ranges)
            frame = {key: source[key] for key in ("id", "camera", "rgb", "time_s", "rgb_sha256")}
            obs = dict(camera="go2_front", captured_at_s=0., evidence="rgb.png", label="box",
                       geometry="masked_lidar", bbox_xyxy=[0, 0, n, n], score=.8, mask="mask.png",
                       position_m=[0., 0., 2.], uncertainty_m=.2, support_pixels=9)
            frame.update(world_from_camera=pose.tolist(), pose_status="resolved", pose_source="interpolated_odometry",
                         range_source="projected_robot_lidar", range_status="projected",
                         registered_depth=path.name, registered_depth_sha256=digest(path), depth_sha256=None,
                         observations=[obs] if i == 0 else [])
            frames.append(frame)
        manifest = self.root / "frames.json"
        manifest.write_text(json.dumps(dict(version=1, frames=sources, room_id="room", epoch="session",
                                            world_frame="metres, z-up")))
        self.report = dict(schema="wendy.simlab.perception.v1", origin="simulated", mode="estimated_lidar",
                           capture_sha256=digest(manifest), frames=frames)
        self.save()

    def save(self):
        (self.trial / "observations.json").write_text(json.dumps(self.report))

    def test_sparse_replay_uses_only_trial_hits_and_rebuilds_from_journal(self):
        # The dense depth path deliberately does not exist.
        self.assertEqual(replay(self.root, self.trial, self.db), 2)
        self.assertEqual(replay(self.root, self.trial, self.db), 0)
        with closing(sqlite3.connect(self.db)) as db:
            obj = db.execute("SELECT id,x,z,state FROM objects").fetchone()
            self.assertEqual(obj[1:], (0., 2., "last_seen"))
            self.assertFalse(db.execute("SELECT 1 FROM voxels WHERE occupied=0 OR x>400").fetchone())
            blob = db.execute("SELECT packet FROM journal WHERE id='0'").fetchone()[0]
            source, observations, _, depth, _ = load_packet(blob)
            self.assertNotIn("depth", source)
            self.assertEqual(source["world_from_camera"], np.eye(4).tolist())
            self.assertEqual(np.count_nonzero(depth), 9)
            self.assertEqual(observations[0]["geometry"], "masked_lidar")
        # All the projected points from frame 1 lie behind this box. A camera-
        # based free-space test would have incorrectly cleared it.
        shutil.rmtree(self.trial)
        revised = np.eye(4)
        revised[0, 3] = 1.
        correct_poses(self.db, room_id="room", epoch="session", revision=1, poses={"0": revised.tolist()})
        with closing(sqlite3.connect(self.db)) as db:
            self.assertEqual(db.execute("SELECT id,x,z,state FROM objects").fetchone(),
                             (obj[0], 1., 2., "last_seen"))
            self.assertFalse(db.execute("SELECT 1 FROM voxels WHERE occupied=0").fetchone())
            self.assertTrue(db.execute("SELECT 1 FROM voxels WHERE x=10 AND y=0 AND z=20").fetchone())

    def test_projected_evidence_is_mandatory(self):
        frame = self.report["frames"][0]
        name = frame.pop("registered_depth")
        self.save()
        with self.assertRaisesRegex(ValueError, "missing projected"):
            replay(self.root, self.trial, self.db)
        frame["registered_depth"] = name
        self.save()
        (self.trial / name).write_bytes(b"changed evidence")
        with self.assertRaisesRegex(ValueError, "capture content differs"):
            replay(self.root, self.trial, self.db)
        (self.trial / name).unlink()
        with self.assertRaises(FileNotFoundError):
            replay(self.root, self.trial, self.db)

    def test_rejects_positions_unsupported_by_registered_points(self):
        self.report["frames"][0]["observations"][0]["position_m"] = [50., 0., 2.]
        self.save()
        with self.assertRaisesRegex(ValueError, "position differs"):
            replay(self.root, self.trial, self.db)
        with closing(sqlite3.connect(self.db)) as db:
            self.assertEqual(db.execute("SELECT count(*) FROM frames").fetchone(), (0,))

    def test_estimated_dense_missing_pose_preserves_image_only(self):
        self.report["mode"] = "estimated_dense"
        manifest = self.root / "frames.json"
        recording = json.loads(manifest.read_text())
        path = self.root / "dense.npy"
        np.save(path, np.ones((11, 11), dtype=np.float32))
        for src, frame in zip(recording["frames"], self.report["frames"], strict=True):
            src.update(depth=path.name, depth_sha256=digest(path))
            frame.update(range_source="simulated_dense_optical_z", range_status="available",
                         depth_sha256=digest(path), observations=[], registered_depth=None,
                         registered_depth_sha256=None)
        self.report["frames"][0].update(world_from_camera=None, pose_status="unavailable")
        manifest.write_text(json.dumps(recording))
        self.report["capture_sha256"] = digest(manifest)
        self.save()
        replay(self.root, self.trial, self.db, limit=1)
        with closing(sqlite3.connect(self.db)) as db:
            self.assertEqual(db.execute("SELECT COUNT(*) FROM voxels").fetchone(), (0,))
        replay(self.root, self.trial, self.db)
        with closing(sqlite3.connect(self.db)) as db:
            lo, hi = db.execute("SELECT MIN(x), MAX(x) FROM voxels").fetchone()
            self.assertLessEqual(lo, 0)
            self.assertLess(hi, 10)


if __name__ == "__main__":
    unittest.main()
