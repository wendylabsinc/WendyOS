import unittest

from go.world.simlab.go2_scene.perception_benchmark import (
    revisit_identity, summarize, verify_image_evidence,
)


class BenchmarkTests(unittest.TestCase):
    def test_identity_counts_keep_unplaced_detections_in_denominator(self):
        rows = [
            {"target": "upper", "frame": "a", "phase": "before", "object_id": "1", "matched": True,
             "position_m": [1, 0, 0], "distance_to_surface_m": .1},
            {"target": "upper", "frame": "b", "phase": "after", "object_id": "2", "matched": True,
             "position_m": [2, 0, 0], "distance_to_surface_m": .3},
            {"target": "lower", "frame": "a", "phase": "before", "object_id": "2", "matched": True,
             "position_m": [2, 0, 0], "distance_to_surface_m": .3},
            {"target": "lower", "frame": "b", "phase": "after", "object_id": None, "matched": True},
            {"target": "box", "frame": "b", "phase": "after", "matched": False},
        ]
        result = summarize(rows, {("a", "upper"): [1.2, 0, 0]})
        self.assertEqual(result["split_ids"], {"upper": ["1", "2"]})
        self.assertEqual(result["wrong_merges"], {"2": ["lower", "upper"]})
        self.assertEqual(result["placed_fraction_of_matches"], .75)
        self.assertEqual(result["paired_3d_samples"], 1)
        self.assertAlmostEqual(result["p95_delta_from_exact_dense_m"], .2)
        self.assertFalse(revisit_identity(rows, "upper")["same_id"])

    def test_dropout_keeps_pixel_evidence_and_rejects_substituted_masks(self):
        obs = {"mask_sha256": "original", "score": .8, "label": "box", "bbox_xyxy": [1, 2, 3, 4]}
        baseline = {"frames": [{"id": "a", "camera": "go2_front", "time_s": 1,
                                "rgb_sha256": "rgb", "observations": [obs]}]}
        frame = dict(baseline["frames"][0], world_from_camera=None,
                     observations=[dict(obs, position_m=None)])
        replays = {"estimated_lidar": {"frames": [frame]}}
        self.assertEqual(verify_image_evidence(baseline, replays, (.5, 1.5)),
                         {"robot_frames_without_pose": 1, "retained_detections": 1})
        frame["observations"][0]["mask_sha256"] = "substituted"
        with self.assertRaisesRegex(ValueError, "mask"):
            verify_image_evidence(baseline, replays, (.5, 1.5))


if __name__ == "__main__":
    unittest.main()
