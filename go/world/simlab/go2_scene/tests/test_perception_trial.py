import hashlib
import json
import tempfile
import unittest
from pathlib import Path

import numpy as np
from PIL import Image

from go.world.simlab.go2_scene.perception_models import BoxDetection, PerceptionModels
from go.world.simlab.go2_scene.perception_score import score_trial
from go.world.simlab.go2_scene.perception_trial import run_trial


class RedDetector:
    provenance = {"model": "red pixel test", "revision": "1"}

    def detect(self, rgb, labels, threshold):
        y, x = np.where(rgb[:, :, 0] > 200)
        return [BoxDetection(labels[0], 1.0, (int(x.min()), int(y.min()), int(x.max()+1), int(y.max()+1)))]


class RedSegmenter:
    provenance = {"model": "red mask test", "revision": "1"}

    def segment(self, rgb, boxes_xyxy):
        return [rgb[:, :, 0] > 200 for _ in boxes_xyxy]


class TrialTests(unittest.TestCase):
    def test_capture_to_evidence_and_independent_scoring(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            frames = []
            for i, (camera, x, offset) in enumerate([("wall", 8, 0), ("mobile", 4, 0.2), ("mobile", 4, None)]):
                frame_id = f"view-{i}"
                rgb = np.zeros((16, 20, 3), dtype=np.uint8)
                rgb[3:13, x:x+8, 0] = 255
                Image.fromarray(rgb).save(root / (frame_id + ".png"))
                pose = np.eye(4)
                if offset is not None:
                    pose[0, 3] = offset
                frames.append({"id": frame_id, "camera": camera, "time_s": i * 3,
                               "rgb": frame_id + ".png", "depth": "depth.npy",
                               "intrinsics": dict(width=20, height=16, fx=40, fy=40, cx=9.5, cy=7.5),
                               "world_from_camera": pose.tolist() if offset is not None else None})
            np.save(root / "depth.npy", np.full((16, 20), 2.0))
            for source in frames:
                source["rgb_sha256"] = hashlib.sha256((root / source["rgb"]).read_bytes()).hexdigest()
            (root / "frames.json").write_text(json.dumps({"version": 1, "frames": frames}))

            # Inference must finish before any instance IDs or target poses exist.
            trial = root / "trial"
            models = PerceptionModels(RedDetector(), RedSegmenter())
            report = run_trial(root, trial, models, ["box"])
            observations = [frame["observations"][0] for frame in report["frames"]]
            np.testing.assert_allclose(observations[0]["position_m"], observations[1]["position_m"])
            self.assertEqual(observations[0]["object_id"], observations[1]["object_id"])
            self.assertIsNone(observations[2]["position_m"])
            self.assertEqual(report["objects"][0]["last_seen_s"], 3)
            self.assertEqual(len(report["objects"]), 1)
            self.assertEqual(report["objects"][0]["freshness"], "last_seen")

            truth = root / "truth"
            truth.mkdir()
            for frame in frames:
                with Image.open(root / frame["rgb"]) as image:
                    labels = np.uint8(np.asarray(image)[:, :, 0] > 200)
                    Image.fromarray(labels).save(truth / (frame["id"] + ".png"))
            (truth / "objects.json").write_text(json.dumps({"objects": [
                {"id": 1, "name": "box", "center_world_m": [0.1, 0, 2.1], "half_extents_m": [.1, .1, .1]}]}))
            scores = score_trial(trial)
            self.assertEqual(scores["totals"]["visible"], 3)
            self.assertEqual(scores["totals"]["matched"], 3)
            self.assertEqual(scores["totals"]["associated_matches"], 2)
            self.assertEqual(scores["matched_mean_iou"], 1)
            self.assertAlmostEqual(scores["matched_p95_distance_to_surface_m"], 0)
            self.assertEqual(scores["object_ids_shared_by_targets"], [])
            with self.assertRaises(FileExistsError):
                run_trial(root, trial, models, ["box"])

            (root / frames[-1]["rgb"]).write_bytes(b"replaced")
            with self.assertRaisesRegex(ValueError, "content differs"):
                run_trial(root, root / "retry", models, ["box"])
            self.assertFalse((root / "retry").exists())


if __name__ == "__main__":
    unittest.main()
