import json
import unittest

import numpy as np

from go.world.simlab.go2_scene.perception_observations import Frame, ObjectMap, observe


def frame(camera="front", at=1, pose=None):
    return Frame(camera, at, f"{camera}-{at}.png",
                 {"width": 32, "height": 24, "fx": 20, "fy": 20, "cx": 15, "cy": 11},
                 np.eye(4) if pose is None else pose, np.full((24, 32), 8.0))


def detection(capture, u=15, v=11):
    mask = np.zeros_like(capture.depth_m, dtype=bool)
    mask[v-1:v+2, u-1:u+2] = True
    capture.depth_m[mask] = 2
    return observe(capture, "tote", 0.83, [u-3, v-3, u+4, v+4], mask)


class PlacedObservationTests(unittest.TestCase):
    def test_moving_camera_yaw_and_translation(self):
        # Second camera faces world +X. The same surface patch is at its right edge.
        pose = np.array([[0, 0, 1, -2], [0, 1, 0, 0], [-1, 0, 0, 3], [0, 0, 0, 1]])
        overhead = detection(frame("fixed"))
        mobile = detection(frame("robot", 2, pose), u=25)
        for obs in (overhead, mobile):
            np.testing.assert_allclose(obs["position_m"], [0, 0, 2], atol=1e-9)
            self.assertEqual(obs["score"], 0.83)
            self.assertEqual(obs["support_pixels"], 9)
            json.dumps(obs, allow_nan=False)
        scene = ObjectMap()
        self.assertEqual(scene.update([overhead])[0]["object_id"],
                         scene.update([mobile])[0]["object_id"])
        mapped, = scene.snapshot(2)
        self.assertEqual(mapped["views"], {"fixed": "fixed-1.png", "robot": "robot-2.png"})

    def test_missing_pose_and_box_only_keep_image_evidence(self):
        f = frame()
        self.assertIsNone(observe(f, "tote", 0.9, [4, 4, 10, 10])["position_m"])
        f.world_from_camera = None
        obs = detection(f)
        self.assertIsNone(obs["position_m"])
        self.assertEqual(obs["geometry"], "image_only")
        self.assertEqual(obs["bbox_xyxy"], [12, 8, 19, 15])
        self.assertEqual(obs["evidence"], "front-1.png")
        scene = ObjectMap()
        self.assertIsNone(scene.update([obs])[0]["object_id"])
        self.assertEqual(scene.snapshot(1), [])

    def test_depth_failures(self):
        f = frame()
        mask = np.ones_like(f.depth_m, dtype=bool)
        f.depth_m[:] = np.nan
        obs = observe(f, "tote", 0.9, [0, 0, 32, 24], mask)
        self.assertEqual(obs["geometry"], "insufficient_depth")
        f.depth_m[:, :16] = 1
        f.depth_m[:, 16:] = 3
        obs = observe(f, "tote", 0.9, [0, 0, 32, 24], mask)
        self.assertIsNone(obs["position_m"])
        self.assertEqual(obs["geometry"], "inconsistent_depth")

    def test_oblique_continuous_surface(self):
        f = frame()
        mask = np.ones_like(f.depth_m, dtype=bool)
        f.depth_m[:] = 2 + np.arange(32) * 0.024
        obs = observe(f, "tote", 0.9, [0, 0, 32, 24], mask)
        self.assertEqual(obs["geometry"], "masked_depth")
        self.assertEqual(obs["support_pixels"], 32 * 24)
        self.assertAlmostEqual(obs["position_m"][2], np.median(f.depth_m))


class AssociationTests(unittest.TestCase):
    def test_ambiguity_and_freshness(self):
        scene = ObjectMap(gate_m=0.6, fresh_for_s=1)
        f = frame()
        observations = scene.update([detection(f, 10), detection(f, 20)])
        ids = [obs["object_id"] for obs in observations]
        self.assertEqual(len(set(ids)), 2)
        obs, = scene.update([detection(frame(at=2))])
        self.assertIsNone(obs["object_id"])
        self.assertEqual(obs["candidate_ids"], ids)
        self.assertEqual(len(scene.snapshot(2)), 2)
        for obj in scene.snapshot(5):
            self.assertEqual(obj["last_seen_s"], 1)
            self.assertEqual(obj["age_s"], 4)
            self.assertEqual(obj["freshness"], "last_seen")

    def test_simultaneous_claims_do_not_merge(self):
        scene = ObjectMap()
        first, = scene.update([detection(frame())])
        f = frame(at=2)
        for obs in scene.update([detection(f, 13), detection(f, 17)]):
            self.assertEqual(obs["candidate_ids"], [first["object_id"]])
            self.assertIsNone(obs["object_id"])

    def test_far_single_candidate_needs_overlapping_measured_support(self):
        scene = ObjectMap(gate_m=0.75)
        known, = scene.update([detection(frame(), 10)])
        weak, = scene.update([detection(frame(at=2), 17)])
        self.assertIsNone(weak["object_id"])
        self.assertEqual(weak["candidate_ids"], [known["object_id"]])
        self.assertEqual(scene.snapshot(2)[0]["last_seen_s"], 1)
        # Both fit the broad search radius. Seeing two disjoint boxes together
        # now supports a second identity without reassigning the first one.
        f = frame(at=3)
        first, second = scene.update([detection(f, 10), detection(f, 17)])
        self.assertEqual(first["object_id"], known["object_id"])
        self.assertIsNotNone(second["object_id"])
        self.assertNotEqual(first["object_id"], second["object_id"])

    def test_clear_mutual_matches_in_nearby_group(self):
        scene = ObjectMap(gate_m=1.2)
        f = frame()
        old = scene.update([detection(f, 10), detection(f, 20)])
        f = frame(at=2)
        new = scene.update([detection(f, 19), detection(f, 11)])
        self.assertEqual([obs["object_id"] for obs in reversed(old)],
                         [obs["object_id"] for obs in new])

    def test_new_neighbour_and_nested_duplicate(self):
        scene = ObjectMap(gate_m=1.2)
        first, = scene.update([detection(frame(), 10)])
        f = frame(at=2)
        known, new, duplicate = detection(f, 10), detection(f, 20), detection(f, 13)
        duplicate["bbox_xyxy"] = [0, 0, 32, 24]
        known, new, duplicate = scene.update([known, new, duplicate])
        self.assertEqual(first["object_id"], known["object_id"])
        self.assertIsNotNone(new["object_id"])
        self.assertNotEqual(new["object_id"], known["object_id"])
        self.assertIsNone(duplicate["object_id"])

    def test_late_camera_view_does_not_replace_newer_evidence(self):
        scene = ObjectMap()
        scene.update([detection(frame("front", 2))])
        scene.update([detection(frame("fixed", 1))])
        obj, = scene.snapshot(2)
        self.assertEqual(obj["last_seen_s"], 2)
        self.assertEqual(obj["evidence"], "front-2.png")
        self.assertEqual(obj["first_seen_s"], 1)


if __name__ == "__main__":
    unittest.main()
