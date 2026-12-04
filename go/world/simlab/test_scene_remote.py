"""Exercise the guest's leased remote and the physics-side read-only connection."""

import http.client
import json
import sys
import threading
import unittest
from contextlib import ExitStack
from http.server import ThreadingHTTPServer
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import Mock, patch

from go2_scene.scene_remote import RemoteReceiver, handlers

sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "simulator/go2/examples/teleop"))
from teleop import DEADMAN_SECONDS, TeleopControl, handler_for


class SceneRemoteTest(unittest.TestCase):
    def setUp(self):
        self.clock = 10.
        self.servers = self.enterContext(ExitStack())
        ports = []
        for handler in handlers(TeleopControl, handler_for, clock=lambda: self.clock):
            server = self.servers.enter_context(ThreadingHTTPServer(("127.0.0.1", 0), handler))
            thread = threading.Thread(target=server.serve_forever, kwargs={"poll_interval": .01}, daemon=True)
            thread.start()
            self.servers.callback(thread.join)
            self.servers.callback(server.shutdown)
            ports.append(server.server_port)
        self.control_port, self.status_port = ports
        self.remote = RemoteReceiver(f"127.0.0.1:{self.status_port}", clock=lambda: self.clock)
        self.sim = SimpleNamespace(mode="standing", command_velocity=Mock(), step=Mock(), stop=Mock())

    def post(self, path, payload, *, observer=False):
        port = self.status_port if observer else self.control_port
        conn = http.client.HTTPConnection("127.0.0.1", port, timeout=1)
        try:
            conn.request("POST", "/api/" + path, json.dumps(payload), {"Content-Type": "application/json"})
            res = conn.getresponse()
            return res.status, json.loads(res.read())
        finally:
            conn.close()

    def drive(self):
        status, grant = self.post("enable", {})
        self.assertEqual(status, 200)
        data = {"session": grant["session"], "sequence": 1, "keys": ["w"], "speed": .55, "turn_speed": .6}
        self.assertEqual(self.post("drive", data)[0], 200)
        return data

    def test_physics_only_observes_leased_commands(self):
        self.assertEqual(self.post("enable", {}, observer=True)[0], 405)
        command = self.drive()
        self.assertEqual(self.post("enable", {})[0], 409)
        self.assertEqual(self.post("drive", command)[0], 409)
        self.remote.step(self.sim, "owner")
        self.sim.command_velocity.assert_called_with(.55, 0., 0., token="owner")
        self.sim.step.assert_called_once()
        self.clock += DEADMAN_SECONDS
        self.remote.step(self.sim, "owner")
        self.sim.command_velocity.assert_called_with(0., 0., 0., token="owner")
        self.assertFalse(self.remote.status()["enabled"])
        self.assertEqual(self.remote.status()["released_count"], 0)

    def test_stop_and_release_are_observable_separately_from_expiry(self):
        command = self.drive()
        self.assertEqual(self.post("drive", {**command, "sequence": 2, "keys": []})[0], 200)
        self.assertEqual(self.post("release", {"session": command["session"], "sequence": 3})[0], 200)
        state = self.remote.status()
        self.assertEqual((state["released_count"], state["zero_drive_count"]), (1, 1))
        self.assertEqual(state["velocity"], [0., 0., 0.])
        self.assertFalse(state["enabled"])

    def test_transient_disconnect_zeros_command_until_next_successful_poll(self):
        self.drive()
        self.remote.step(self.sim, "owner")
        self.clock += .04
        with patch.object(http.client.HTTPConnection, "request", side_effect=BrokenPipeError()):
            self.remote.step(self.sim, "owner")
            self.sim.command_velocity.assert_called_with(0., 0., 0., token="owner")
        self.remote.step(self.sim, "owner")
        self.sim.command_velocity.assert_called_with(0., 0., 0., token="owner")
        self.clock += .04
        self.remote.step(self.sim, "owner")
        self.sim.command_velocity.assert_called_with(.55, 0., 0., token="owner")
        self.assertEqual(self.sim.step.call_count, 4)

    def test_persistent_disconnect_aborts_after_bounded_retry_period(self):
        with patch.object(http.client.HTTPConnection, "connect", side_effect=ConnectionRefusedError("offline")):
            self.remote.step(self.sim, "owner")
            self.clock += 3
            with self.assertRaisesRegex(RuntimeError, "unreachable"):
                self.remote.step(self.sim, "owner")
        self.sim.command_velocity.assert_called_once_with(0., 0., 0., token="owner")
        self.sim.step.assert_called_once()

    def test_malformed_status_aborts_immediately(self):
        self.drive()
        self.remote.step(self.sim, "owner")
        self.clock += .04
        malformed = Mock(status=200, read=lambda: b'{"enabled":"true","velocity":[0.55,0,0],"heartbeat_remaining":9}')
        with patch.object(http.client, "HTTPConnection") as connection:
            connection.return_value.getresponse.return_value = malformed
            with self.assertRaisesRegex(ValueError, "invalid"):
                self.remote.step(self.sim, "owner")
        self.sim.stop.assert_called_once_with(token="owner")
        self.sim.step.assert_called_once()

    def test_status_code_error_stops_without_retry(self):
        with patch.object(http.client, "HTTPConnection") as connection:
            connection.return_value.getresponse.return_value.status = 503
            with self.assertRaisesRegex(RuntimeError, "HTTP 503"):
                self.remote.step(self.sim, "owner")
            connection.assert_called_once()
        self.sim.stop.assert_called_once_with(token="owner")
        self.sim.step.assert_not_called()
