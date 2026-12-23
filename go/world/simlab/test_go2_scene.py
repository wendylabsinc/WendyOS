"""Test room authoring and offline build failures without downloading robot assets."""

import json
import subprocess
import sys
import tempfile
import unittest
import xml.etree.ElementTree as ET
from pathlib import Path

from go2_scene.room import build_scene

HERE = Path(__file__).resolve().parent
MANIFEST = HERE.parents[1] / "simulator/go2/assets.lock.json"


class Go2SceneTests(unittest.TestCase):
    def test_cameras_and_target_are_attached_to_the_expected_bodies(self):
        with tempfile.TemporaryDirectory() as temporary:
            source = Path(temporary) / "robot.xml"
            scene = Path(temporary) / "scene.xml"
            source.write_text("""
                <mujoco><statistic/><asset>
                  <material name="white"/><material name="metal"/>
                  <material name="black"/><material name="gray"/>
                </asset><worldbody><body name="base"><freejoint/>
                  <geom type="sphere" size=".1"/>
                </body></worldbody></mujoco>
            """)
            build_scene(source, scene)
            root = ET.parse(scene).getroot()
            mounts = {
                "base": "go2_front",
                "ip_camera_mount": "ip_camera",
                "esp32_mount": "esp32_sensorlink",
            }
            for body, camera in mounts.items():
                selector = f"worldbody/body[@name='{body}']/camera[@name='{camera}']"
                self.assertIsNotNone(root.find(selector), camera)
            crate = root.find("worldbody/geom[@name='case2']")
            self.assertIsNotNone(crate)
            self.assertEqual(crate.get("type"), "box")
            self.assertNotEqual(crate.get("contype"), "0")
            self.assertNotEqual(crate.get("conaffinity"), "0")

    def test_corrupt_offline_bundle_cannot_publish_a_room(self):
        with tempfile.TemporaryDirectory() as temporary:
            assets = Path(temporary) / "inputs"
            out = Path(temporary) / "room"
            for entry in json.loads(MANIFEST.read_text())["files"]:
                path = assets / entry["path"]
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_bytes(b"incorrect")
            run = subprocess.run(
                [
                    sys.executable,
                    str(HERE / "go2_scene/prepare.py"),
                    "--assets",
                    str(assets),
                    "--out",
                    str(out),
                ],
                check=False,
                capture_output=True,
                text=True,
            )
            self.assertNotEqual(run.returncode, 0)
            self.assertIn("missing or invalid: robot/go2.xml", run.stderr)
            self.assertFalse(out.exists())


if __name__ == "__main__":
    unittest.main()
