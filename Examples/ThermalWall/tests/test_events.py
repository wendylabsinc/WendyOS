import gc
import json
import os
import socket
import struct
import sys
import tempfile
import threading
import unittest
import warnings

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))

import app
import wendydata

ALERT = {
    "id": "a1b2c3d4e5f6",
    "time": 1764700000.0,
    "rule_id": "9f8e7d6c",
    "rule_text": "If the maximum of Camera 4 is above 30.0 °C for 5 s, alert Dana",
    "sensor_id": "/sensorlink/porch_board/thermal",
    "sensor_name": "Camera 4",
    "metric": "max",
    "comparison": "above",
    "value": 31.26,
    "threshold": 30.0,
    "recipient": "Dana",
    "delivery": app.DELIVERY_MOCK,
    "wendy_data": None,
    "acknowledged": False,
}


class EventPayload(unittest.TestCase):
    def test_the_record_a_campaign_triggers_on(self):
        record = app.build_alert_event("thermal_alert", ALERT)
        self.assertEqual(record["version"], 1)
        self.assertEqual(record["type"], "event")
        self.assertEqual(record["name"], "thermal_alert")
        self.assertIsInstance(record["client_boottime_nanos"], int)
        self.assertGreater(record["client_boottime_nanos"], 0)
        self.assertIsInstance(record["boot_id"], str)
        self.assertEqual(
            record["attributes"],
            {
                "sensor_id": "/sensorlink/porch_board/thermal",
                "sensor_name": "Camera 4",
                "metric": "max",
                "value": 31.26,
                "threshold": 30.0,
                "rule_id": "9f8e7d6c",
            },
        )
        self.assertEqual(
            sorted(record), ["attributes", "boot_id", "client_boottime_nanos", "name", "type", "version"]
        )

    def test_the_event_name_is_configurable(self):
        self.assertEqual(app.build_alert_event("oven_too_hot", ALERT)["name"], "oven_too_hot")

    def test_the_record_frames_as_length_prefixed_json(self):
        frame = wendydata.frame_record(app.build_alert_event("thermal_alert", ALERT))
        (length,) = struct.unpack(">I", frame[:4])
        self.assertEqual(length, len(frame) - 4)
        self.assertEqual(json.loads(frame[4:])["attributes"]["sensor_name"], "Camera 4")


class Emitter(unittest.TestCase):
    def test_no_socket_means_wendy_data_is_not_available(self):
        with tempfile.TemporaryDirectory() as tmp:
            emitter = app.WendyDataEmitter("thermal_alert", os.path.join(tmp, "data.sock"))
            self.assertEqual(emitter.emit(ALERT), "Wendy Data not available")

    def serve_one(self, path, state, received):
        """A stand-in for the agent's data socket: read one record, ack it."""
        server = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        server.bind(path)
        server.listen(1)

        def run():
            connection, _ = server.accept()
            with connection:
                (length,) = struct.unpack(">I", connection.recv(4))
                body = b""
                while len(body) < length:
                    body += connection.recv(length - len(body))
                received.append(json.loads(body))
                ack = json.dumps({"version": 1, "state": state}).encode()
                connection.sendall(struct.pack(">I", len(ack)) + ack)
            server.close()

        thread = threading.Thread(target=run, daemon=True)
        thread.start()
        return thread

    def test_the_ack_state_comes_back(self):
        for state in ("buffered", "recorded", "rejected"):
            with tempfile.TemporaryDirectory() as tmp:
                path = os.path.join(tmp, "d.sock")
                if len(path) > 100:
                    self.skipTest("temporary directory path is too long for a Unix socket")
                received = []
                thread = self.serve_one(path, state, received)
                emitter = app.WendyDataEmitter("thermal_alert", path)
                if state == "rejected":
                    with self.assertLogs("wendydata", level="WARNING"):
                        result = emitter.emit(ALERT)
                else:
                    result = emitter.emit(ALERT)
                emitter.close()
                thread.join(timeout=5)
                self.assertEqual(result, state)
                self.assertEqual(received[0]["name"], "thermal_alert")
                self.assertEqual(received[0]["attributes"]["rule_id"], "9f8e7d6c")

    def test_a_dead_socket_file_means_not_available(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = os.path.join(tmp, "d.sock")
            if len(path) > 100:
                self.skipTest("temporary directory path is too long for a Unix socket")
            leftover = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
            leftover.bind(path)
            leftover.close()  # the file stays, nobody listens
            emitter = app.WendyDataEmitter("thermal_alert", path)
            # The copied client leaves a refused socket for the garbage
            # collector to close; that is its business, not this test's.
            with warnings.catch_warnings():
                warnings.simplefilter("ignore", ResourceWarning)
                with self.assertLogs("wendydata", level="WARNING"):
                    self.assertEqual(emitter.emit(ALERT), "Wendy Data not available")
                gc.collect()


if __name__ == "__main__":
    unittest.main()
