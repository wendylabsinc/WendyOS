import json
import os
import shutil
import signal
import socket
import subprocess
import tempfile
import threading
import time
import unittest
from pathlib import Path
from unittest.mock import patch

from go2_scene.lite_node import (
    digest,
    efuses,
    firmware_files,
    jpeg_dimensions,
    lite_node,
    probe_uart,
)


class LiteNodeTests(unittest.TestCase):
    def test_camera_follows_app_format_after_reboot(self):
        formats = ["ok 1600 1200 JPEG 15", "ok 0 0 NONE 0", "ok 320 240 RGB565 10", "ok 640 480 JPEG 10"]
        with patch("go2_scene.lite_node.camera_command", side_effect=formats):
            self.assertEqual([jpeg_dimensions(1234) for _ in formats], [(1600, 1200), None, None, (640, 480)])

    def test_firmware_identity_is_local_and_distinct_per_entity(self):
        mac, fuse = efuses("bench-sensor")
        self.assertEqual(len(fuse), 336)
        self.assertEqual(fuse[24:30][::-1].hex(":"), mac)
        self.assertEqual(fuse[29] & 3, 2)
        self.assertEqual(efuses("bench-sensor"), (mac, fuse))
        self.assertNotEqual(efuses("other-sensor")[0], mac)

    def test_both_build_layouts_require_matched_pairs(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp).resolve()
            (root / "build").mkdir()
            (root / "flash.bin").touch()
            with self.assertRaises(ValueError):
                firmware_files(root)
            (root / "build/wendy_mcu.elf").touch()
            with self.assertRaises(ValueError):
                firmware_files(root)
            (root / "blank-flash.bin").touch()
            self.assertEqual(firmware_files(root), (root / "blank-flash.bin", root / "build/wendy_mcu.elf"))
            (root / "firmware.elf").touch()
            self.assertEqual(firmware_files(root), (root / "flash.bin", root / "firmware.elf"))

    def test_probe_waits_for_firmware_to_echo_current_nonce(self):
        with socket.socket() as server:
            server.bind(("127.0.0.1", 0))
            server.listen()
            endpoint = f"127.0.0.1:{server.getsockname()[1]}"
            def echo():
                with server.accept()[0] as conn:
                    probe = conn.recv(4096)
                    nonce = probe.split(b" ")[-1]
                    conn.sendall(b"stale boot text\n" + nonce[:8])
                    conn.sendall(nonce[8:])
                    conn.recv(8)
            task = threading.Thread(target=echo)
            task.start()
            self.assertEqual(probe_uart(endpoint, timeout=2), "WendyCom UART echo")
            task.join(2)
            self.assertFalse(task.is_alive())

    @unittest.skipUnless(os.getenv("WENDY_SIM_LITE_FIRMWARE") and os.getenv("WENDY_SIM_ESP_EMULATOR"),
                         "requires an ESP32-S3 UART0 build and esp-emu with the OV2640 part")
    def test_two_live_devices_and_replaced_camera_frame(self):
        from PIL import Image
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp).resolve()
            frame = root / "frame.jpg"
            Image.new("RGB", (32, 24), (20, 80, 160)).save(frame)
            source, _ = firmware_files(os.environ["WENDY_SIM_LITE_FIRMWARE"])
            original_hash = digest(source)
            probes = []
            with lite_node("sensor-a", None, root, root, register_probe=probes.append) as a:
                with lite_node("sensor-b", None, root, root) as b:
                    for key in ("mac", "pid", "endpoint", "state_dir", "flash"):
                        self.assertNotEqual(a[key], b[key], key)
                    self.assertEqual(a["firmware_sha256"], original_hash)
                    self.assertEqual(b["firmware_sha256"], original_hash)
                    probes[0]()
                    self.assertEqual(probe_uart(a["endpoint"]), a["readiness"])
                    private_input = Path(a["state_dir"]) / "camera.jpg"
                    before = digest(private_input)
                    replacement = root / "next.jpg"
                    Image.new("RGB", (32, 24), (160, 90, 20)).save(replacement)
                    stamp = frame.stat().st_mtime_ns
                    os.utime(replacement, ns=(stamp, stamp))
                    replacement.replace(frame)
                    end = time.monotonic() + 3
                    while time.monotonic() < end and digest(private_input) == before:
                        time.sleep(.05)
                    self.assertNotEqual(digest(private_input), before)
                self.assertEqual(probe_uart(a["endpoint"]), a["readiness"])
                with self.assertRaises(OSError):
                    socket.create_connection(("127.0.0.1", int(b["endpoint"].split(":")[1])), timeout=.5)
            self.assertEqual(digest(source), original_hash)

    @unittest.skipUnless(os.getenv("WENDY_SIMLAB_LITE_APPS") == "1",
                         "set WENDY_SIMLAB_LITE_APPS=1 for a full native app deployment with esp-emu and EIM")
    def test_run_native_camera_app_through_ota(self):
        from PIL import Image

        repo = Path(__file__).resolve().parents[3]
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp).resolve()
            app = root / "app"
            shutil.copytree(repo / "Examples/MuJoCoSceneApps/esp32", app,
                            ignore=shutil.ignore_patterns("build", "managed_components", "sdkconfig",
                                                         "sdkconfig.old", "dependencies.lock", ".wendy-build"))
            cli = root / "wendy"
            subprocess.run(["go", "build", "-o", cli, "./go/cmd/wendy"], cwd=repo, check=True, timeout=600)
            env = dict(os.environ, WENDY_CONFIG_DIR=str(root / "cli"), WENDY_ANALYTICS="false")
            Image.new("RGB", (48, 36), (60, 20, 130)).save(root / "frame.jpg")
            with lite_node("sensorlink", None, root, root / "emulator") as node:
                command = [cli, "--device", "sim-uart:" + node["endpoint"]]
                subprocess.run([*command, "run", "--detach", "--yes"], cwd=app, env=env, check=True, timeout=900)
                info = subprocess.check_output([*command, "--json", "device", "info"], env=env, timeout=30)
                self.assertEqual(json.loads(info)["version"], "0.1.0")
                with (root / "app.log").open("wb") as log:
                    reader = subprocess.Popen([*command, "device", "logs"], stdout=log, stderr=log, env=env)
                    try:
                        deadline = time.monotonic() + 30
                        while time.monotonic() < deadline:
                            if b"scene-camera app running, heartbeat" in (root / "app.log").read_bytes():
                                break
                            if reader.poll() is not None:
                                self.fail("Wendy Lite log stream closed before the app heartbeat")
                            time.sleep(.1)
                        else:
                            self.fail("no camera app heartbeat after the OTA reboot")
                    finally:
                        if reader.poll() is None:
                            reader.send_signal(signal.SIGINT)
                            try:
                                reader.wait(timeout=4)
                            except subprocess.TimeoutExpired:
                                reader.kill()
                                reader.wait()
