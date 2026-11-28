import hashlib
import json
import os
import subprocess
import tempfile
import threading
import time
import unittest
import urllib.error
import urllib.request
from http.server import ThreadingHTTPServer
from pathlib import Path
from unittest.mock import patch

from go.world.simlab.go2_scene import agent_pose
from go.world.simlab.go2_scene.agent_node import AgentNodes


class AgentInputTest(unittest.TestCase):
    def test_a_frame_is_served_only_when_its_bytes_match_the_simulation_receipt(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "observation.json").write_text(json.dumps({"frame_sha256": hashlib.sha256(b"good").hexdigest()}))
            frame = root / "frame.jpg"
            frame.write_bytes(b"partial")
            with patch.object(agent_pose, "INPUTS", root), ThreadingHTTPServer(("127.0.0.1", 0), agent_pose.InputHandler) as server:
                thread = threading.Thread(target=server.serve_forever, daemon=True)
                thread.start()
                try:
                    url = f"http://127.0.0.1:{server.server_port}/frame.jpg"
                    with self.assertRaises(urllib.error.HTTPError) as failure:
                        urllib.request.urlopen(url, timeout=2)
                    self.assertEqual(failure.exception.code, 503)
                    failure.exception.close()
                    frame.write_bytes(b"good")
                    with urllib.request.urlopen(url, timeout=2) as response:
                        self.assertEqual(int(response.headers["Content-Length"]), 4)
                        self.assertEqual(response.read(), b"good")
                finally:
                    server.shutdown()
                    thread.join()


@unittest.skipUnless(os.environ.get("WENDY_SIMLAB_AGENT_INTEGRATION") == "1",
                     "set WENDY_SIMLAB_AGENT_INTEGRATION=1 to run Linux agents in Docker")
class AgentNodeIntegrationTest(unittest.TestCase):
    def test_two_agents_have_distinct_endpoints_inputs_and_lifetimes(self):
        with tempfile.TemporaryDirectory() as inputs:
            root = Path(inputs)
            mount = root / "input"
            mount.mkdir()
            receipt = mount / "observation.json"
            observation = {"sequence": 1, "time_s": 3.25, "position_m": [1, 2, 0.3]}
            receipt.write_text(json.dumps(observation))
            cli = root / "wendy"
            repo = Path(__file__).resolve().parents[3]
            subprocess.run(["go", "build", "-o", cli, "./go/cmd/wendy"], cwd=repo, check=True, timeout=600)
            env = dict(os.environ, WENDY_CONFIG_DIR=str(root / "cli"),
                       XDG_CACHE_HOME=str(root / "cache"), WENDY_ANALYTICS="false")
            with AgentNodes() as agents:
                go2 = agents.start("go2")
                camera = agents.start("ip_camera", input_dir=mount)
                self.assertNotEqual(go2.endpoint, camera.endpoint)
                self.assertEqual(go2.probe()["hostname"], "go2")
                self.assertEqual(camera.probe()["hostname"], "ip-camera")
                self.assertEqual(go2.readiness["binary_sha256"], camera.readiness["binary_sha256"])
                with self.assertRaisesRegex(ValueError, "duplicate"):
                    agents.start("ip-camera")
                command = [cli, "--device", camera.endpoint, "--json", "device", "logs", "--service",
                           camera.readiness["pose_log_service"], "--tail", "1", "--no-follow", "--read-only"]
                first = json.loads(subprocess.check_output(command, env=env, timeout=15))
                self.assertEqual(json.loads(first["body"]), observation)
                self.assertEqual(first["service"], "mujoco-scene")
                self.assertTrue(first["timestamp"].endswith("Z"))
                observation.update(sequence=2, time_s=4.75, position_m=[2, 3, 0.3])
                staged = mount / "next.json"
                staged.write_text(json.dumps(observation))
                staged.replace(receipt)
                received = subprocess.check_output(
                    ["docker", "exec", camera.container, "cat", "/run/wendy-sim/observation.json"]
                )
                self.assertEqual(json.loads(received), observation)
                deadline = time.monotonic() + 5
                while time.monotonic() < deadline:
                    latest = json.loads(subprocess.check_output(command, env=env, timeout=15))
                    if json.loads(latest["body"]) == observation:
                        break
                    time.sleep(.1)
                else:
                    self.fail("updated pose did not arrive through the agent telemetry API")
                inspected = json.loads(subprocess.check_output(["docker", "inspect", camera.container]))[0]
                inputs_mount = next(m for m in inspected["Mounts"] if m["Destination"] == "/run/wendy-sim")
                self.assertFalse(inputs_mount["RW"])
                self.assertEqual(camera.readiness["app_runtime"], "containerd")
                self.assertFalse(inspected["HostConfig"]["Privileged"])
                self.assertEqual(inspected["HostConfig"]["CgroupnsMode"], "private")
                self.assertFalse(inspected["HostConfig"]["Devices"])
                self.assertFalse(any(m["Destination"].endswith(".sock") for m in inspected["Mounts"]))
                for node in (go2, camera):
                    subprocess.run(["docker", "exec", node.container, "ctr", "version"], check=True, capture_output=True)
                script = "import sys,urllib.request; print(urllib.request.urlopen(sys.argv[1], timeout=2).read().decode())"
                value = subprocess.check_output(["docker", "exec", camera.container, "python3", "-c", script,
                                                 camera.readiness["app_input_url"] + "/observation.json"])
                self.assertEqual(json.loads(value), observation)
                go2.close()
                self.assertEqual(camera.probe()["hostname"], "ip-camera")
                failed_probe = patch("go.world.simlab.go2_scene.agent_node.AgentNode.probe",
                                     side_effect=RuntimeError("failed readiness"))
                with failed_probe, self.assertRaisesRegex(RuntimeError, "failed readiness"):
                    agents.start("test-failure")
                self.assertFalse(self.container_exists(agents.network + "-test-failure"))
            self.assertFalse(self.container_exists(go2.container))
            self.assertFalse(self.container_exists(camera.container))
            self.assertNotEqual(subprocess.run(["docker", "network", "inspect", agents.network],
                                               capture_output=True, check=False).returncode, 0)

    @staticmethod
    def container_exists(name):
        return subprocess.run(["docker", "container", "inspect", name], capture_output=True, check=False).returncode == 0


if __name__ == "__main__":
    unittest.main()
