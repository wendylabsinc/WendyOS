"""Exercise scene bindings, entity lifecycle, and each node's sensor feed."""

import hashlib
import json
import tempfile
import unittest
from functools import partial
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import MagicMock, patch

from go2_scene import entities


def binding_model():
    # The front camera is one link below the Go2 base.
    bodies = {"world": 0, "base": 1, "ip_camera_mount": 2, "head": 3, "esp32_mount": 4}
    cameras = {"go2_front": 0, "ip_camera": 1, "esp32_sensorlink": 2}
    return SimpleNamespace(
        body=lambda name: SimpleNamespace(id=bodies[name]),
        camera=lambda name: SimpleNamespace(id=cameras[name]),
        body_parentid=[0, 0, 0, 1, 0],
        cam_bodyid=[3, 2, 4],
    )


class SessionTests(unittest.TestCase):
    def setUp(self):
        root = tempfile.TemporaryDirectory()
        self.addCleanup(root.cleanup)
        self.config = Path(root.name) / "runtime.json"
        self.directory = Path(root.name) / "session"
        self.model = binding_model()

    def load(self, value):
        self.config.write_text(json.dumps(value))
        return entities.load_config(self.config, self.model)

    def test_generic_binding_and_runtime_paths(self):
        config = self.load(
            {
                "inspection-1": {
                    "runtime": "wendy-lite",
                    "body": "base",
                    "camera": "go2_front",
                    "firmware": "build/firmware.bin",
                    "emulator": "tools/esp",
                },
                "ip-camera": "wendy-agent",
            }
        )
        node = config["inspection-1"]
        self.assertEqual(node["camera"], "go2_front")
        self.assertEqual(node["body"], "base")
        self.assertEqual(
            node["firmware"], self.config.parent.resolve() / "build/firmware.bin"
        )
        self.assertEqual(node["emulator"], self.config.parent.resolve() / "tools/esp")
        self.assertEqual(config["ip-camera"]["body"], "ip_camera_mount")

    def test_invalid_configuration(self):
        for spec, reason in [
            ({"cart": "wendy-agent"}, "requires a body and a camera"),
            (
                {"go2": {"runtime": "wendy-agent", "camera": "ip_camera"}},
                "not attached",
            ),
            (
                {"ip-camera": {"runtime": "wendy-agent", "firmware": "fw"}},
                "unknown option",
            ),
            (
                {"go2": {"runtime": "wendy-lite", "body": "absent"}},
                "unknown scene body",
            ),
            ({"esp32-sensorlink": "wendy-lite"}, "WENDY_SIM_LITE_FIRMWARE"),
        ]:
            with (
                self.subTest(spec=spec),
                patch.dict("os.environ", clear=True),
                self.assertRaisesRegex(ValueError, reason),
            ):
                self.load(spec)
        self.config.write_text('{"go2":"wendy-agent","go2":"wendy-lite"}')
        with self.assertRaisesRegex(ValueError, "duplicate key"):
            entities.load_config(self.config, self.model)

    def test_remote_rejects_a_camera_or_lite_go2(self):
        for config in (
            {"ip-camera": "wendy-agent"},
            {"go2": {"runtime": "wendy-agent", "body": "ip_camera_mount", "camera": "ip_camera"}},
            {"go2": {"runtime": "wendy-lite", "firmware": "build/firmware.elf"}},
        ):
            self.config.write_text(json.dumps(config))
            with self.subTest(config=config), self.assertRaisesRegex(ValueError, "go2 Wendy Agent"):
                with entities.entity_session(self.config, self.directory, self.model, None, None, remote=True):
                    self.fail("remote session attached to the wrong device")

    def start_session(self, specs):
        self.config.write_text(json.dumps(specs))
        inputs = MagicMock(samples=0, probes=[])
        inputs.check.side_effect = partial(entities.SceneInputs.check, inputs)

        def publish(_):
            inputs.samples += 1

        inputs.publish.side_effect = publish
        self.enterContext(patch.object(entities, "SceneInputs", return_value=inputs))

        agents = MagicMock()
        agents.__enter__.return_value = agents
        self.enterContext(patch("go2_scene.agent_node.AgentNodes", return_value=agents))
        lite = MagicMock()
        lite.return_value.__enter__.return_value = {"uart_endpoint": "test-uart"}
        self.enterContext(patch("go2_scene.lite_node.lite_node", lite))
        session = entities.entity_session(
            self.config, self.directory, self.model, object(), None
        )
        return session, agents, lite

    def receipt(self):
        return json.loads((self.directory / "session.json").read_text())

    def test_mixed_session_stops_both_backends(self):
        session, agents, lite = self.start_session(
            {
                "go2": "wendy-agent",
                "tag-1": {
                    "runtime": "wendy-lite",
                    "body": "ip_camera_mount",
                    "camera": "ip_camera",
                    "firmware": "tag.bin",
                },
            }
        )
        agents.start.return_value.readiness = {"endpoint": "test-agent"}
        with session as nodes:
            active = self.receipt()
            self.assertEqual(active["status"], "ready")
            self.assertEqual(active["entities"]["go2"]["endpoint"], "test-agent")
            self.assertEqual(active["entities"]["tag-1"]["uart_endpoint"], "test-uart")
            self.assertEqual(nodes.samples, 1)
            nodes.publish(object())
            agents.start.assert_called_once_with(
                "go2", input_dir=self.directory / "go2/input"
            )
            lite.assert_called_once_with(
                "tag-1",
                self.config.parent.resolve() / "tag.bin",
                self.directory / "tag-1/input",
                self.directory / "tag-1/runtime",
                emulator=None,
                register_probe=nodes.probes.append,
            )
        agents.__exit__.assert_called_once()
        lite.return_value.__exit__.assert_called_once()
        self.assertEqual(self.receipt()["status"], "stopped")
        self.assertEqual(self.receipt()["observation_count_per_entity"], 2)

    def test_partial_start_cleans_up_and_records_failure(self):
        session, agents, lite = self.start_session(
            {
                "esp32-sensorlink": {"runtime": "wendy-lite", "firmware": "esp.bin"},
                "go2": "wendy-agent",
                "ip-camera": "wendy-agent",
            }
        )
        agents.start.side_effect = [
            MagicMock(readiness={"endpoint": "test-agent"}),
            RuntimeError("camera boot failed"),
        ]
        with self.assertRaisesRegex(RuntimeError, "camera boot failed"), session:
            self.fail("failed startup yielded a running session")
        agents.__exit__.assert_called_once()
        lite.return_value.__exit__.assert_called_once()
        state = self.receipt()
        self.assertEqual(state["status"], "failed")
        self.assertIn("camera boot failed", state["error"])
        self.assertEqual(set(state["entities"]), {"go2", "esp32-sensorlink"})
        self.assertEqual(state["observation_count_per_entity"], 1)

    def test_failed_input_setup_leaves_a_receipt(self):
        self.config.write_text('{"go2":"wendy-agent"}')
        with (
            patch.object(
                entities, "SceneInputs", side_effect=OSError("storage unavailable")
            ),
            self.assertRaisesRegex(OSError, "storage unavailable"),
            entities.entity_session(
                self.config, self.directory, self.model, object(), None
            ),
        ):
            self.fail("failed input setup yielded a running session")
        receipt = self.receipt()
        self.assertEqual(receipt["status"], "failed")
        self.assertEqual(receipt["observation_count_per_entity"], 0)
        self.assertIn("storage unavailable", receipt["error"])

    def test_lost_agent_at_session_end_marks_the_run_failed(self):
        session, agents, _ = self.start_session({"go2": "wendy-agent"})
        node = agents.start.return_value
        node.readiness = {"endpoint": "test-agent"}
        node.probe.side_effect = RuntimeError("agent stopped early")
        with (
            self.assertRaisesRegex(RuntimeError, "agent stopped early"),
            session as inputs,
        ):
            self.assertEqual(inputs.probes, [node.probe])
        agents.__exit__.assert_called_once()
        self.assertEqual(self.receipt()["status"], "failed")


class SensorInputTests(unittest.TestCase):
    def test_feeds_contain_only_the_bound_pose_and_frame(self):
        try:
            import mujoco
            import numpy as np
            from PIL import Image
        except ImportError:
            self.skipTest("requires the native scene dependencies")
        model = mujoco.MjModel.from_xml_string("""
          <mujoco><worldbody>
            <body name="mobile"><freejoint/><geom size=".1"/><camera name="front"/></body>
            <body name="tripod" pos="4 2 1"><camera name="overhead"/></body>
          </worldbody></mujoco>
        """)
        data = mujoco.MjData(model)
        config = {
            "mobile-1": {"body": "mobile", "camera": "front"},
            "tripod-2": {"body": "tripod", "camera": "overhead"},
        }
        renderer = MagicMock()

        def render():
            camera = renderer.update_scene.call_args.kwargs["camera"]
            shade = {"front": 45, "overhead": 175}[camera]
            return np.full((8, 8, 3), shade, dtype=np.uint8)

        renderer.render.side_effect = render
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            inputs = entities.SceneInputs(root, config, model, renderer)
            inputs.publish(data)
            data.qpos[:3] = [0.5, 0.25, 0.125]
            data.time = 3
            inputs.publish(data)
            self.assertEqual(inputs.samples, 2)
            for name, shade, position in [
                ("mobile-1", 45, [0.5, 0.25, 0.125]),
                ("tripod-2", 175, [4, 2, 1]),
            ]:
                directory = root / name / "input"
                frame = directory / "frame.jpg"
                observation = json.loads((directory / "observation.json").read_text())
                self.assertEqual(observation["entity"], name)
                self.assertEqual(observation["camera"], config[name]["camera"])
                self.assertEqual(observation["position_m"], position)
                self.assertEqual(observation["quaternion_wxyz"], [1, 0, 0, 0])
                self.assertEqual(
                    (observation["time_s"], observation["sequence"]), (3, 1)
                )
                self.assertEqual(
                    observation["frame_sha256"],
                    hashlib.sha256(frame.read_bytes()).hexdigest(),
                )
                with Image.open(frame) as image:
                    self.assertEqual(image.getpixel((0, 0)), (shade, shade, shade))


if __name__ == "__main__":
    unittest.main()
