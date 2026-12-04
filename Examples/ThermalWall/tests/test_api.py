import json
import os
import struct
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))

import app
import sensors
from store import Store

SENSOR = "/sensorlink/porch_board/thermal"
OTHER = "/sensorlink/shed_board/thermal"


class FakeClock:
    def __init__(self, now=1000.0):
        self.now = now

    def __call__(self):
        return self.now


class FakeSource:
    error = None


class FakeEmitter:
    event_name = "thermal_alert"

    def __init__(self, state=app.WENDY_DATA_UNAVAILABLE):
        self.state = state
        self.sent = []

    def emit(self, alert):
        self.sent.append(dict(alert))
        return self.state


def grid(*celsius):
    return struct.pack(f"<{len(celsius)}h", *(int(round(c * 50)) for c in celsius))


class WallCase(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.clock = FakeClock()
        self.hub = sensors.SensorHub(stale_after=3.0, clock=self.clock)
        self.source = FakeSource()
        self.emitter = FakeEmitter()
        self.wall = self.new_wall()

    def new_wall(self):
        return app.ThermalWall(
            "sim", self.hub, self.source, Store(self.tmp.name), self.emitter, clock=self.clock, wall_clock=self.clock
        )

    def read(self, topic, *celsius):
        self.hub.ingest_image(topic, "16SC1", len(celsius), 1, len(celsius) * 2, False, grid(*celsius))

    def call(self, method, path, body=None):
        raw = b"" if body is None else (body if isinstance(body, bytes) else json.dumps(body).encode())
        status, content_type, payload = self.wall.handle(method, path, raw)
        if content_type == app.JSON:
            return status, json.loads(payload)
        self.assertEqual(content_type, app.TEXT)
        return status, payload.decode()

    def rule(self, **overrides):
        body = {
            "sensor": SENSOR,
            "metric": "max",
            "comparison": "above",
            "threshold": 30,
            "hold_seconds": 2,
            "recipient": "Dana",
        }
        body.update(overrides)
        return body


class Validation(WallCase):
    def assert_bad(self, method, path, body, fragment):
        status, message = self.call(method, path, body)
        self.assertEqual(status, 400, message)
        self.assertIsInstance(message, str)  # a plain message, not JSON
        self.assertIn(fragment, message)

    def test_rule_bodies(self):
        self.assert_bad("POST", "/api/rules", None, "JSON body is required")
        self.assert_bad("POST", "/api/rules", b"{nope", "not valid JSON")
        self.assert_bad("POST", "/api/rules", b"\xff\xfe", "not valid JSON")
        self.assert_bad("POST", "/api/rules", [1, 2], "must be a JSON object")
        self.assert_bad("POST", "/api/rules", self.rule(metric="mode"), "metric must be one of")
        self.assert_bad("POST", "/api/rules", self.rule(comparison="near"), "comparison must be one of")
        self.assert_bad("POST", "/api/rules", self.rule(threshold="hot"), "threshold must be a number")
        self.assert_bad("POST", "/api/rules", self.rule(hold_seconds=-5), "hold_seconds must be between")
        self.assert_bad("POST", "/api/rules", self.rule(recipient=""), "recipient")
        self.assert_bad("POST", "/api/rules", self.rule(sensor="porch"), "sensor must be")
        self.assert_bad("POST", "/api/rules", self.rule(id="mine"), "unknown field: id")
        self.assertEqual(self.call("GET", "/api/state")[1]["rules"], [])  # nothing slipped in

    def test_update_is_validated_like_create(self):
        _, created = self.call("POST", "/api/rules", self.rule())
        self.assert_bad("PUT", f"/api/rules/{created['id']}", self.rule(threshold=None), "threshold must be a number")
        self.assert_bad("PUT", "/api/rules/not%20an%20id", self.rule(), "not a valid rule id")
        self.assertEqual(self.call("GET", "/api/state")[1]["rules"][0]["threshold"], 30.0)

    def test_sensor_name_bodies(self):
        self.read(SENSOR, 20, 21)
        self.assert_bad("PUT", "/api/sensors/name", None, "JSON body is required")
        self.assert_bad("PUT", "/api/sensors/name", {"name": "x"}, "id must be")
        self.assert_bad("PUT", "/api/sensors/name", {"id": SENSOR}, "name must be text")
        self.assert_bad("PUT", "/api/sensors/name", {"id": SENSOR, "name": 4}, "name must be text")
        self.assert_bad("PUT", "/api/sensors/name", {"id": SENSOR, "name": "x" * 81}, "at most 80")
        self.assert_bad("PUT", "/api/sensors/name", {"id": SENSOR, "name": "x", "colour": 1}, "unknown field")

    def test_unknown_things_are_404_and_wrong_methods_405(self):
        self.assertEqual(self.call("PUT", "/api/sensors/name", {"id": "/nope", "name": "x"})[0], 404)
        self.assertEqual(self.call("PUT", "/api/rules/deadbeef", self.rule())[0], 404)
        self.assertEqual(self.call("DELETE", "/api/rules/deadbeef")[0], 404)
        self.assertEqual(self.call("POST", "/api/alerts/deadbeef/ack")[0], 404)
        self.assertEqual(self.call("GET", "/api/nothing")[0], 404)
        self.assertEqual(self.call("GET", "/elsewhere")[0], 404)
        self.assertEqual(self.call("POST", "/api/state")[0], 405)
        self.assertEqual(self.call("GET", "/api/rules")[0], 405)


class State(WallCase):
    def test_everything_the_page_needs(self):
        self.read(SENSOR, 20.04, 21.06, 31.98)
        self.hub.ingest_image("/thermal/s_1/temperature", "mono16", 2, 1, 4, False, b"\x00" * 4)
        status, state = self.call("GET", "/api/state")
        self.assertEqual(status, 200)
        self.assertEqual(state["mode"], "sim")
        self.assertIsNone(state["source_error"])
        self.assertEqual(state["event_name"], "thermal_alert")
        by_id = {s["id"]: s for s in state["sensors"]}
        live = by_id[SENSOR]
        self.assertEqual(live["grid"], [20.0, 21.1, 32.0])  # flat, Celsius, one decimal
        self.assertEqual((live["min"], live["average"], live["max"]), (20.0, 24.4, 32.0))
        self.assertEqual(live["hot"], [2, 0])
        self.assertEqual(live["name"], "porch_board · thermal")
        self.assertFalse(live["stale"])
        unsupported = by_id["/thermal/s_1/temperature"]
        self.assertEqual(unsupported["detail"], "unsupported format mono16")
        self.assertIsNone(unsupported["grid"])
        self.assertIsNone(unsupported["max"])

    def test_stale_flag_and_age(self):
        self.read(SENSOR, 20)
        self.clock.now += 7.5
        sensor = self.call("GET", "/api/state")[1]["sensors"][0]
        self.assertTrue(sensor["stale"])
        self.assertEqual(sensor["age_seconds"], 7.5)

    def test_the_live_sources_graph_is_in_the_state(self):
        self.assertIsNone(self.call("GET", "/api/state")[1]["graph"])  # a source without a graph
        self.source.graph = {"topics": 4, "sensors": 0, "read_at": 1234.5}
        self.assertEqual(self.call("GET", "/api/state")[1]["graph"], {"topics": 4, "sensors": 0, "read_at": 1234.5})

    def test_a_source_error_is_reported_not_hidden(self):
        self.source.error = "ROS 2 is not available in this process"
        state = self.call("GET", "/api/state")[1]
        self.assertEqual(state["source_error"], "ROS 2 is not available in this process")
        self.assertEqual(state["sensors"], [])


class RulesAndNames(WallCase):
    def test_rule_lifecycle(self):
        self.read(SENSOR, 20)
        status, created = self.call("POST", "/api/rules", self.rule())
        self.assertEqual(status, 201)
        self.assertEqual(created["text"], "If the maximum of porch_board · thermal is above 30.0 °C for 2 s, alert Dana")
        self.assertTrue(created["enabled"])
        rule_id = created["id"]

        status, updated = self.call("PUT", f"/api/rules/{rule_id}", self.rule(sensor="*", hold_seconds=0, enabled=False))
        self.assertEqual(status, 200)
        self.assertEqual(updated["id"], rule_id)
        self.assertEqual(updated["text"], "If the maximum of any sensor is above 30.0 °C, alert Dana")
        self.assertFalse(updated["enabled"])

        self.assertEqual(self.call("DELETE", f"/api/rules/{rule_id}"), (200, {"deleted": rule_id}))
        self.assertEqual(self.call("GET", "/api/state")[1]["rules"], [])

    def test_rule_text_follows_the_sensor_name(self):
        self.read(SENSOR, 20)
        self.call("POST", "/api/rules", self.rule())
        status, renamed = self.call("PUT", "/api/sensors/name", {"id": SENSOR, "name": "  Camera   4 "})
        self.assertEqual((status, renamed["name"], renamed["custom_name"]), (200, "Camera 4", "Camera 4"))
        state = self.call("GET", "/api/state")[1]
        self.assertEqual(state["sensors"][0]["name"], "Camera 4")
        self.assertEqual(state["rules"][0]["text"], "If the maximum of Camera 4 is above 30.0 °C for 2 s, alert Dana")

        # An empty name clears it.
        status, cleared = self.call("PUT", "/api/sensors/name", {"id": SENSOR, "name": ""})
        self.assertEqual((cleared["name"], cleared["custom_name"]), ("porch_board · thermal", None))
        self.assertIn("porch_board", self.call("GET", "/api/state")[1]["rules"][0]["text"])

    def test_rules_and_names_survive_a_restart(self):
        self.read(SENSOR, 20)
        _, created = self.call("POST", "/api/rules", self.rule())
        self.call("PUT", "/api/sensors/name", {"id": SENSOR, "name": "Camera 4"})
        self.wall = self.new_wall()  # a new process reading the same file
        state = self.call("GET", "/api/state")[1]
        self.assertEqual([r["id"] for r in state["rules"]], [created["id"]])
        self.assertEqual(state["rules"][0]["text"], "If the maximum of Camera 4 is above 30.0 °C for 2 s, alert Dana")
        self.assertEqual(state["sensors"][0]["name"], "Camera 4")

    def test_a_rule_whose_sensor_is_gone_stays_and_says_so(self):
        self.call("POST", "/api/rules", self.rule(sensor="/sensorlink/gone/thermal"))
        rule = self.call("GET", "/api/state")[1]["rules"][0]
        self.assertFalse(rule["sensor_present"])
        self.assertIn("gone · thermal", rule["text"])

    def test_a_failed_save_is_reported(self):
        blocker = os.path.join(self.tmp.name, "blocker")
        with open(blocker, "w") as handle:
            handle.write("a file where the directory should be")
        with self.assertLogs("thermalwall", level="ERROR"):
            self.wall = app.ThermalWall("sim", self.hub, self.source, Store(blocker), self.emitter, clock=self.clock)
            self.assertIn("could not be read", self.call("GET", "/api/state")[1]["storage_error"])
            status, _ = self.call("POST", "/api/rules", self.rule())
        self.assertEqual(status, 201)  # the rule works for now, and the page says it will not last
        self.assertIn("not being saved", self.call("GET", "/api/state")[1]["storage_error"])


class Alerts(WallCase):
    def fire(self, **rule_overrides):
        self.call("POST", "/api/rules", self.rule(hold_seconds=0, **rule_overrides))
        self.read(SENSOR, 20, 31.26)
        with self.assertLogs("thermalwall", level="INFO"):
            self.wall.tick()
        return self.call("GET", "/api/state")[1]

    def test_a_fired_rule_logs_a_mock_alert(self):
        state = self.fire()
        (alert,) = state["alerts"]
        self.assertEqual(alert["rule_text"], "If the maximum of porch_board · thermal is above 30.0 °C, alert Dana")
        self.assertEqual(alert["sensor_name"], "porch_board · thermal")
        self.assertEqual(alert["value"], 31.26)
        self.assertEqual(alert["recipient"], "Dana")
        self.assertEqual(alert["delivery"], "mock: nothing was sent")
        self.assertEqual(alert["wendy_data"], "Wendy Data not available")
        self.assertEqual(alert["time"], self.clock.now)
        self.assertFalse(alert["acknowledged"])
        self.assertEqual(state["sensors"][0]["firing_rules"], [alert["rule_id"]])
        self.assertEqual(state["rules"][0]["firing_sensors"], [SENSOR])

    def test_the_ack_state_of_the_event_is_recorded(self):
        self.emitter.state = "recorded"
        self.assertEqual(self.fire()["alerts"][0]["wendy_data"], "recorded")

    def test_one_alert_per_excursion_and_newest_first(self):
        self.fire(sensor="*")
        self.wall.tick()
        self.wall.tick()
        self.assertEqual(len(self.call("GET", "/api/state")[1]["alerts"]), 1)
        self.read(OTHER, 44)
        self.clock.now += 1
        with self.assertLogs("thermalwall", level="INFO"):
            self.wall.tick()
        alerts = self.call("GET", "/api/state")[1]["alerts"]
        self.assertEqual([a["sensor_id"] for a in alerts], [OTHER, SENSOR])
        self.assertEqual(len(self.emitter.sent), 2)

    def test_a_stale_sensor_raises_no_alert(self):
        self.call("POST", "/api/rules", self.rule(hold_seconds=0))
        self.read(SENSOR, 20, 45)
        self.clock.now += 10  # no frames for ten seconds
        self.wall.tick()
        self.assertEqual(self.call("GET", "/api/state")[1]["alerts"], [])

    def test_acknowledge(self):
        alert = self.fire()["alerts"][0]
        status, acked = self.call("POST", f"/api/alerts/{alert['id']}/ack")
        self.assertEqual((status, acked["acknowledged"]), (200, True))
        self.assertTrue(self.call("GET", "/api/state")[1]["alerts"][0]["acknowledged"])

    def test_editing_a_rule_makes_it_hold_again(self):
        state = self.fire()
        rule_id = state["rules"][0]["id"]
        self.call("PUT", f"/api/rules/{rule_id}", self.rule(hold_seconds=0, threshold=31))
        with self.assertLogs("thermalwall", level="INFO"):
            self.wall.tick()
        self.assertEqual(len(self.call("GET", "/api/state")[1]["alerts"]), 2)


if __name__ == "__main__":
    unittest.main()
