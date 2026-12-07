import json
from pathlib import Path
import sys
import tempfile
import time
import unittest
from unittest.mock import MagicMock, patch
import io
import subprocess

import numpy as np
from PIL import Image

sys.path.insert(0, str(Path(__file__).resolve().parents[3] / "go/simulator/g1/tools"))
from camera_runtime import Localizer, ambiguity_margin, sha
from camera_scorer import camera_descriptor
from house.vision import Vision, LiveCamera
from house.world import World
from house.site import SiteScene


class VisionTests(unittest.TestCase):
    def test_live_capture_keeps_full_sensor_resolution(self):
        camera = LiveCamera.__new__(LiveCamera)
        camera.source = "sensorlink:camera"
        source, decoder = MagicMock(), MagicMock()
        source.stdout, decoder.stdout = io.BytesIO(), io.BytesIO()
        source.poll.return_value = decoder.poll.return_value = 0
        encoded = io.BytesIO()
        Image.new('RGB', (2048, 1536), (100, 120, 140)).save(encoded, format='JPEG')
        decoder.communicate.return_value = encoded.getvalue(), b''
        # FFmpeg may return 69 for missing initial H.264 headers even when a
        # subsequent keyframe decoded and produced a complete JPEG.
        decoder.returncode = 69
        with patch("house.vision.subprocess.Popen", side_effect=[source, decoder]) as popen:
            rgb = camera.capture()
        self.assertEqual(rgb.shape, (1536,2048,3))
        self.assertNotIn('-vf', popen.call_args_list[1].args[0])

    def test_live_capture_timeout_releases_source_and_decoder(self):
        camera = LiveCamera.__new__(LiveCamera)
        camera.source = "sensorlink:camera"
        source, decoder = MagicMock(), MagicMock()
        source.stdout, decoder.stdout = io.BytesIO(), io.BytesIO()
        source.poll.return_value = decoder.poll.return_value = None
        decoder.communicate.side_effect = subprocess.TimeoutExpired("ffmpeg", 8)
        with patch("house.vision.subprocess.Popen", side_effect=[source, decoder]):
            with self.assertRaises(subprocess.TimeoutExpired):
                camera.capture()
        for process in (source, decoder):
            process.terminate.assert_called_once()
            self.assertTrue(process.stdout.closed)

    def test_scan_coordinates_floor_and_obstacle_clearance(self):
        preview = {"bounds": [[-2, -2, -1.5], [2, 2, 1.5]], "meshes": [
            {"category": "Floor", "vertices": [[-2, -2, -1.5], [2, -2, -1.5], [2, 2, -1.5], [-2, 2, -1.5]],
             "triangles": [[0, 1, 2], [0, 2, 3]]}]}
        scene = SiteScene(dict(schema="wendy.house-site.v1", preview=preview, floor_z=-1.5,
                               boxes=[dict(x=0, y=0, z=.5, a=np.pi/4, size=[1., .2, .5])]))
        self.assertTrue(scene.valid_pose([1.5, 1.5]))
        self.assertFalse(scene.valid_pose([2.5, 0]))
        self.assertFalse(scene.valid_pose([.5, .5]), "rotated furniture must exclude camera placements")
        self.assertTrue(scene.valid_pose([.7, -.7]))
        self.assertIn('0.0', scene.xml())
        self.assertNotEqual(scene.scene_hash(dict(fovy_deg=60)), scene.scene_hash(dict(fovy_deg=50)))
        for pose in scene.rigs().values():
            self.assertTrue(scene.valid_pose(pose[:2]))

    def test_expired_capture_and_reset_do_not_keep_a_pose(self):
        world = World()
        vision = Vision(world, "")
        vision.status = "ready"
        vision.rows = [dict(id="camera", run_id=world.run_id, captured_at=100, pose=[1, 2, 0], candidate_pose=[1, 2, 0], status="estimated")]
        with patch('house.vision.time.time', return_value=110):
            self.assertEqual(vision.snapshot()["cameras"][0]["pose"], [1, 2, 0])
        vision.rows[0]["captured_at"] = time.time()-11
        self.assertIsNone(vision.snapshot()["cameras"][0]["pose"])
        self.assertIsNone(vision.snapshot()["cameras"][0]["candidate_pose"])
        vision.rows[0]["captured_at"] = time.time()
        self.assertEqual(vision.snapshot()["cameras"][0]["pose"], [1, 2, 0])
        world.reset()
        self.assertEqual(vision.snapshot()["cameras"][0]["status"], "stale")
        self.assertIsNone(vision.snapshot()["cameras"][0]["pose"])

    def test_ambiguity_compares_distinct_positions_and_wrapped_headings(self):
        scores = np.array([5., 4.99, 4.9])
        nearby = np.array([[0, 0, np.pi-.01], [.1, 0, -np.pi+.01], [2, 0, 0]])
        self.assertAlmostEqual(ambiguity_margin(scores, nearby), .1)

    def test_bundle_integrity_blank_rejection_and_image_only_input(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            image = np.zeros((90, 160, 3), dtype=np.uint8)
            image[:, 80:] = 255
            descriptors = np.array([camera_descriptor(image)] * 32)
            poses = np.column_stack((np.arange(32), np.zeros(32), np.zeros(32))).astype(np.float32)
            np.savez(root / "bank.npz", descriptors=descriptors, poses=poses)
            np.savez(root / "runtime.npz", mean=np.zeros(28), std=np.ones(28), w0=np.zeros((1, 28)), b0=np.zeros(1))
            info = dict(schema="wendy.camera-runtime.v1", scene_sha256="scene", hidden=[],
                        calibration=dict(scale=1., bias=10.), source_weights_sha256="weights", threshold=.9,
                        max_distance=1., min_margin=.1, camera=dict(height_m=1.2),
                        files={name: sha(root/name) for name in ("runtime.npz", "bank.npz")})
            (root / "runtime.json").write_text(json.dumps(info))
            model = Localizer(root, "scene")
            self.assertIsNone(model.infer(image)["pose"], "ambiguous identical appearances must abstain")
            model.info["min_margin"] = 0.
            self.assertEqual(model.infer(image)["pose"], [0., 0., 0.])
            model.info["frame"] = "site-id/model-revision"
            self.assertEqual(model.infer(image)["frame"], "site-id/model-revision")
            self.assertIsNone(model.infer(np.zeros_like(image))["pose"])
            with self.assertRaisesRegex(ValueError, "reference scene"):
                Localizer(root, "different-scene")
            with (root / "bank.npz").open("ab") as stream:
                stream.write(b"tampered")
            with self.assertRaisesRegex(ValueError, "checksum"):
                Localizer(root, "scene")


if __name__ == "__main__":
    unittest.main()
