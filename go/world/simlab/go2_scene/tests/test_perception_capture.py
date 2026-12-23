import json
import os
import sys
import tempfile
import unittest
from pathlib import Path

import mujoco
import numpy as np
from PIL import Image

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from perception_capture import capture, evaluation_objects
from room import build_scene


class CaptureTests(unittest.TestCase):
    def test_seeded_geometry_and_truth(self):
        with tempfile.TemporaryDirectory() as tmp:
            source, scene = Path(tmp) / "robot.xml", Path(tmp) / "scene.xml"
            source.write_text("""
                <mujoco><statistic/><asset><material name="white"/><material name="metal"/>
                <material name="black"/><material name="gray"/></asset><worldbody>
                <body name="base"><freejoint/><geom type="sphere" size=".1"/></body>
                </worldbody></mujoco>
            """)
            build_scene(source, scene)
            default = scene.read_bytes()
            variants = []
            for seed in (0, 23, 23):
                build_scene(source, scene, layout_seed=seed)
                variants.append(scene.read_bytes())
                model = mujoco.MjModel.from_xml_path(str(scene))
                data = mujoco.MjData(model)
                mujoco.mj_forward(model, data)
                labels, objects = evaluation_objects(model, data)
                supports = [model.geom(n).id for n in ("room_floor", "worktop0", "worktop1",
                                                       "rack_shelf0", "rack_shelf1")]
                for item in objects:
                    geom = model.geom(item["name"]).id
                    pos, half = data.geom_xpos[geom], model.geom_size[geom]
                    self.assertEqual(item["center_world_m"], pos.tolist())
                    self.assertTrue(any(
                        abs(pos[2] - half[2] - data.geom_xpos[s, 2] - model.geom_size[s, 2]) < 1e-7
                        and (np.abs(pos[:2] - data.geom_xpos[s, :2]) + half[:2] <= model.geom_size[s, :2]).all()
                        for s in supports
                    ), item)
                    for other in objects:
                        if other["id"] <= item["id"]:
                            continue
                        separation = np.abs(pos - other["center_world_m"]) - half - other["half_extents_m"]
                        self.assertGreater(max(separation), 0, (item, other))
                    if item["name"].startswith("case"):
                        band = model.geom(item["name"].replace("case", "caseband")).id
                        self.assertEqual(labels[band], labels[geom])
                        np.testing.assert_allclose(data.geom_xpos[band] - pos, [0, 0, half[2] * .58])
            self.assertNotEqual(default, variants[0])
            self.assertNotEqual(variants[0], variants[1])
            self.assertEqual(variants[1], variants[2])

    def test_invalid_times_fail_before_loading_scene(self):
        for times in ([], [-1], [float("nan")], [float("inf")], [20]):
            with self.subTest(times=times), self.assertRaises(ValueError):
                capture(Path("unused"), Path("unused"), times)

    @unittest.skipUnless(os.environ.get("WENDY_SIM_GO2_SCENE"), "requires the prepared Go2 room")
    def test_camera_geometry_and_evaluation_isolation(self):
        scene = Path(os.environ["WENDY_SIM_GO2_SCENE"])
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            scored, plain = root / "scored", root / "plain"
            frames = capture(scene, scored, times=[0, 6], width=256, height=144, truth=True)
            unscored = capture(scene, plain, times=[0], width=256, height=144)
            self.assertFalse((plain / "truth").exists())
            for before, after in zip(unscored, frames, strict=False):
                self.assertEqual(before, after)
                for key in ["rgb", "depth"]:
                    self.assertEqual((plain / before[key]).read_bytes(), (scored / after[key]).read_bytes())

            np.testing.assert_allclose([f["time_s"] for f in frames], [0, 0, 6, 6], atol=1e-8)
            poses = [np.array(f["world_from_camera"]) for f in frames]
            np.testing.assert_allclose(poses[0], poses[2])
            self.assertGreater(np.linalg.norm(poses[1][:3, 3] - poses[3][:3, 3]), .9)
            self.assertGreater(np.linalg.norm(poses[1][:3, :3] - poses[3][:3, :3]), .01)
            self.assertEqual(json.loads((scored / "frames.json").read_text())["frames"], frames)

            # Project labeled surfaces into the room. This catches depth vs ray
            # range, stale pose, optical axis signs, pixel origin and RGB-D drift.
            objects = json.loads((scored / "truth/objects.json").read_text())["objects"]
            for frame, pose in zip(frames, poses, strict=True):
                depth = np.load(scored / frame["depth"])
                with Image.open(scored / frame["rgb"]) as image:
                    self.assertEqual(image.size, (256, 144))
                with Image.open(scored / "truth" / (frame["id"] + ".png")) as image:
                    labels = np.asarray(image)
                self.assertEqual(depth.shape, labels.shape)
                self.assertEqual(depth.dtype, np.float32)
                self.assertTrue(np.isfinite(depth).all())
                self.assertTrue(np.any(depth == 0))
                np.testing.assert_allclose(np.linalg.det(pose[:3, :3]), 1)
                k = frame["intrinsics"]
                checked = 0
                for obj in objects:
                    v, u = np.where(labels == obj["id"])
                    if len(u) < 60:
                        continue
                    z = depth[v, u]
                    optical = np.column_stack(((u - k["cx"]) / k["fx"] * z,
                                               (v - k["cy"]) / k["fy"] * z, z))
                    world = np.einsum("ij,kj->ki", pose[:3, :3], optical) + pose[:3, 3]
                    # Exterior samples include the case's decorative 3 mm band.
                    box_error = np.max(np.abs(world - obj["center_world_m"]) - obj["half_extents_m"], axis=1)
                    self.assertLess(np.median(np.abs(box_error)), .008, (frame["id"], obj["name"]))
                    checked += 1
                self.assertGreaterEqual(checked, 2)


if __name__ == "__main__":
    unittest.main()
