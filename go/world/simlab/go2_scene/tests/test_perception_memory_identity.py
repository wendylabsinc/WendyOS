"""Persistent room identity must survive detector resets, motion and gaps in coverage."""

import json
import sqlite3
import tempfile
import unittest
from pathlib import Path

import mujoco
import numpy as np

from go.world.simlab.go2_scene.memory_identity import (
    IDENTITY_SCHEMA,
    appearance,
    resolve_frame,
)
from go.world.simlab.go2_scene.perception_trial import run_trial
from go.world.simlab.go2_scene.spatial_memory import RoomMemory
from go.world.simlab.go2_scene.tests.test_perception_spatial_memory import (
    RedToolboxDetector,
    save_frame,
)


class IdentityTests(unittest.TestCase):
    def setUp(self):
        self.db = sqlite3.connect(":memory:")
        self.addCleanup(self.db.close)
        self.db.executescript(
            """
            CREATE TABLE frames (id TEXT, camera TEXT, time_s REAL);
            CREATE TABLE objects (id TEXT PRIMARY KEY, label TEXT, x REAL, y REAL, z REAL,
                state TEXT, uncertainty_m REAL, last_seen_s REAL);
        """
            + IDENTITY_SCHEMA
        )
        red = np.full((100, 3), [210, 20, 30], dtype=np.uint8)
        marked = red.copy()
        marked[:28] = [230, 230, 210]
        self.red, self.marked = appearance(red), appearance(marked)

    def view(self, time, items, cleared=(), camera="front"):
        source = {"id": f"f{time}", "camera": camera, "time_s": time}
        self.db.execute("INSERT INTO frames VALUES (?,?,?)", tuple(source.values()))
        obs, features = [], []
        for i, (x, feature) in enumerate(items):
            obs.append(
                {
                    "label": "toolbox",
                    "object_id": f"object-{i + 1}",
                    "position_m": [x, 2, 1],
                    "bbox_xyxy": [60 + x * 10, 40, 70 + x * 10, 50],
                    "uncertainty_m": 0.12,
                    "geometry": "masked_depth",
                }
            )
            features.append(feature)
        result = resolve_frame(self.db, source, obs, features, set(cleared))
        for o, (oid, _) in zip(obs, result, strict=True):
            if oid:
                self.db.execute(
                    "INSERT OR REPLACE INTO objects VALUES(?,?,?,?,?,?,?,?)",
                    (oid, o["label"], *o["position_m"], "last_seen", 0.12, time),
                )
        return result

    def test_single_descriptor_from_an_earlier_room_is_resumed(self):
        [(oid, _)] = self.view(0, [(0, self.red)])
        self.db.execute(
            "UPDATE identity_appearance SET descriptor=? WHERE id=?", (json.dumps(self.red), oid)
        )
        self.assertEqual(self.view(1, [(0, self.red)]), [(oid, [])])

    def test_different_cameras_see_different_faces_and_both_are_remembered(self):
        blue = appearance(np.full((100, 3), [20, 30, 210], dtype=np.uint8))
        [(room_id, _)] = self.view(0, [(0, self.red)])
        self.assertEqual(self.view(1, [(0.22, blue)], camera="side"), [(room_id, [])])
        # The new point is 0.30 m from the blue face, but still on the red face.
        self.assertEqual(self.view(2, [(-0.08, self.red)]), [(room_id, [])])

    def test_plain_replacement_at_a_known_cleared_site_gets_a_new_id(self):
        [(first, _)] = self.view(0, [(0, self.red)])
        self.view(1, [])
        self.db.execute("UPDATE objects SET state='cleared' WHERE id=?", (first,))
        [(replacement, _)] = self.view(2, [(0, self.red)])
        self.assertIsNotNone(replacement)
        self.assertNotEqual(first, replacement)

    def test_marked_move_retains_identity_and_requires_clearing(self):
        [(marked, _), (plain, _)] = self.view(0, [(0, self.marked), (1, self.red)])
        self.view(1, [(1, self.red)])
        hidden_move, _ = self.view(2, [(3, self.marked), (1, self.red)])
        self.assertEqual(hidden_move, (None, [marked]))
        moved = self.view(3, [(1, self.red), (3, self.marked)], cleared=[marked])
        self.assertEqual(moved, [(plain, []), (marked, [])])

    def test_identical_objects_swapped_during_occlusion_are_ambiguous(self):
        original = self.view(0, [(0, self.red), (2, self.red)])
        self.view(1, [])
        swapped = self.view(2, [(2, self.red), (0, self.red)])
        both = sorted(oid for oid, _ in original)
        self.assertEqual(swapped, [(None, both), (None, both)])
        self.assertEqual(self.view(3, [(0, self.red), (2, self.red)]), swapped)

    def test_two_candidates_competing_for_one_room_id_do_not_overwrite_it(self):
        [(room_id, _)] = self.view(0, [(0, self.red)])
        ambiguous = self.view(1, [(-0.15, self.red), (0.15, self.red)])
        self.assertEqual(ambiguous, [(None, [room_id]), (None, [room_id])])

    def test_simultaneously_visible_mark_prevents_remote_merge(self):
        [(room_id, _)] = self.view(0, [(0, self.marked)])
        same, second = self.view(1, [(0, self.marked), (2, self.marked)])
        self.assertEqual(same, (room_id, []))
        self.assertIsNotNone(second[0])
        self.assertNotEqual(second[0], room_id)


class ShelfMoveTests(unittest.TestCase):
    def render_trial(self, marked):
        class PaintedBoxes(RedToolboxDetector):
            def infer(self, rgb, labels, threshold):
                detections = super().infer(rgb, labels, threshold)
                # Include the light decal inside each red face in its observed mask.
                for d in detections:
                    left, top, right, bottom = d.box_xyxy
                    d.mask[top:bottom, left:right] = True
                return detections

        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        root = Path(tmp.name)
        for name in ("rgb", "depth"):
            (root / name).mkdir()
        decal = (
            (
                '<geom name="mark" type="box" size=".075 .004 .15" '
                'pos="-.1 1.995 .8" rgba=".91 .91 .84 1"/>'
            )
            if marked
            else ""
        )
        model = mujoco.MjModel.from_xml_string(f"""<mujoco>
          <visual><headlight ambient="1 1 1" diffuse="0 0 0" specular="0 0 0"/></visual>
          <worldbody>
            <camera name="front" pos="0 0 1.4" xyaxes="1 0 0 0 0 1" fovy="56"/>
            <geom type="box" size="4 .05 2" pos="0 4.05 1.4"/>
            <geom name="a" type="box" size=".25 .08 .16" pos="0 2.08 .8" rgba=".86 .08 .12 1"/>
            <geom name="b" type="box" size=".25 .08 .16" pos="0 2.08 1.9" rgba=".86 .08 .12 1"/>
            {decal}
            <geom name="panel" type="box" size=".8 .04 .8" pos="-4 1 1.4"/>
          </worldbody>
        </mujoco>""")
        data = mujoco.MjData(model)
        frames = []
        with mujoco.Renderer(model, height=128, width=192) as renderer:
            for t in range(3):
                model.geom_pos[model.geom("panel").id, 0] = 0 if t == 1 else -4
                if t == 2 and marked:
                    model.geom_pos[model.geom("a").id, 0] += 1.1
                    model.geom_pos[model.geom("mark").id, 0] += 1.1
                elif t == 2:
                    model.geom_pos[model.geom("a").id, 2] = 1.9
                    model.geom_pos[model.geom("b").id, 2] = 0.8
                data.time = t
                mujoco.mj_forward(model, data)
                frames.append(save_frame(model, data, renderer, "front", t, root, None))
        manifest = {"version": 1, "world_frame": "MuJoCo room, metres, +Z up", "frames": frames}
        (root / "frames.json").write_text(json.dumps(manifest))
        trial = run_trial(root, root / "trial", PaintedBoxes(), ["toolbox"])
        with RoomMemory(root / "map.sqlite", "shelves", "epoch") as memory:
            for frame, detection in zip(frames, trial["frames"], strict=True):
                memory.ingest(root, root / "trial", frame, detection["observations"])
        db = sqlite3.connect(root / "map.sqlite")
        self.addCleanup(db.close)
        return [
            db.execute(
                "SELECT object_id,observation FROM sightings WHERE frame=? ORDER BY ordinal",
                (frame["id"],),
            ).fetchall()
            for frame in frames
        ]

    def test_mujoco_marked_toolbox_keeps_both_locations(self):
        initial, covered, moved = self.render_trial(marked=True)
        self.assertEqual(covered, [])
        self.assertEqual((len(initial), len(moved)), (2, 2))

        def lower(sightings):
            return next(
                (oid, json.loads(obs)["position_m"])
                for oid, obs in sightings
                if json.loads(obs)["position_m"][2] < 1.2
            )

        first_id, first_place = lower(initial)
        moved_id, new_place = lower(moved)
        self.assertIsNotNone(first_id)
        self.assertEqual(moved_id, first_id)
        np.testing.assert_allclose(first_place, [0, 2, 0.8], atol=0.045)
        np.testing.assert_allclose(new_place, [1.1, 2, 0.8], atol=0.045)

    def test_mujoco_unobserved_swap_retains_both_candidates(self):
        initial, covered, swapped = self.render_trial(marked=False)
        self.assertEqual(covered, [])
        originals = sorted(oid for oid, _ in initial)
        self.assertEqual(len(set(originals)), 2)
        self.assertEqual(len(swapped), 2)
        for oid, raw in swapped:
            self.assertIsNone(oid)
            self.assertEqual(json.loads(raw)["candidate_ids"], originals)
