import json
import os
import sys
import tempfile
import unittest
import xml.etree.ElementTree as ET
from pathlib import Path

import numpy as np
from PIL import Image

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from perception_scenario import MOVE_AT_S, SHELF_PAIR, THIRD_BOX, capture_scenario, shelf_room


@unittest.skipUnless(os.getenv("WENDY_SIM_GO2_SCENE"), "set WENDY_SIM_GO2_SCENE to a prepared scene.xml")
class ShelfRevisitTests(unittest.TestCase):
    def test_boxes_are_identical_and_on_different_shelves(self):
        scene = Path(os.environ["WENDY_SIM_GO2_SCENE"])
        with tempfile.TemporaryDirectory() as tmp:
            root = ET.parse(shelf_room(scene, Path(tmp))).getroot()
            pair = [root.find(f".//geom[@name='{name}']") for name in SHELF_PAIR]
            for field in ("size", "rgba"):
                self.assertEqual(pair[0].get(field), pair[1].get(field))
            for i, geom in enumerate(pair):
                center = np.fromstring(geom.get("pos"), sep=" ")
                size = np.fromstring(geom.get("size"), sep=" ")
                shelf = root.find(f".//geom[@name='rack_shelf{i}']")
                surface = float(shelf.get("pos").split()[2]) + float(shelf.get("size").split()[2])
                self.assertAlmostEqual(center[2] - size[2], surface)

    def test_hidden_move_is_unobservable_until_robot_looks_back(self):
        scene = Path(os.environ["WENDY_SIM_GO2_SCENE"])
        paired_frames = []
        with tempfile.TemporaryDirectory() as tmp:
            for name in ("revisit", "relocation"):
                out = Path(tmp) / name
                frames = capture_scenario(scene, out, name, 320, 180, True, sensor_seed=19)
                paired_frames.append(frames)
                meta = json.loads((out / "truth/scenario.json").read_text())
                objects = json.loads((out / "truth/objects.json").read_text())["objects"]
                labels = {o["name"]: o["id"] for o in objects}
                with np.load(out / "sensors.npz", allow_pickle=False) as sensor:
                    self.assertGreaterEqual(sensor["pose_time_s"][-1], frames[-1]["time_s"] + .25 - 1e-9)
                headings = []
                initial = meta["frames"][frames[0]["id"]]["centers_world_m"]
                for f in frames:
                    self.assertEqual(f["camera"], "go2_front")
                    truth = meta["frames"][f["id"]]
                    with Image.open(out / "truth" / (f["id"] + ".png")) as image:
                        mask = np.asarray(image)
                    counts = [np.count_nonzero(mask == labels[target]) for target in (*SHELF_PAIR, THIRD_BOX)]
                    if truth["phase"] in ("before", "after"):
                        self.assertGreater(min(counts), 80)
                    if truth["phase"] == "hidden":
                        self.assertEqual(max(counts), 0)
                    for target, pos in truth["centers_world_m"].items():
                        displacement = np.linalg.norm(np.subtract(pos, initial[target]))
                        if name == "relocation" and target == THIRD_BOX and f["time_s"] >= MOVE_AT_S:
                            self.assertGreater(displacement, 1.0)
                        else:
                            self.assertAlmostEqual(displacement, 0.0)
                    direction = np.array(f["world_from_camera"])[:2, 2]
                    headings.append(np.arctan2(direction[1], direction[0]))
                self.assertGreater(headings[0] - min(headings), np.deg2rad(120))
                self.assertLess(abs(headings[0] - headings[-1]), np.deg2rad(15))
                if name == "relocation":
                    self.assertAlmostEqual(meta["relocation_time_s"], MOVE_AT_S)
                else:
                    self.assertIsNone(meta["relocation_time_s"])
            for a, b in zip(*paired_frames, strict=True):
                if a["time_s"] < 12.5:
                    self.assertEqual(a["rgb_sha256"], b["rgb_sha256"])
                    self.assertEqual(a["depth_sha256"], b["depth_sha256"])
                elif a["time_s"] > 16:
                    self.assertNotEqual(a["rgb_sha256"], b["rgb_sha256"])


if __name__ == "__main__":
    unittest.main()
