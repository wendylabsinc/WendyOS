import os
import struct
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))

import app
import campaign
import sensors
from store import Store


class Render(unittest.TestCase):
    def body(self, text):
        """The YAML without its comments and blank lines."""
        return [line for line in text.splitlines() if line.strip() and not line.lstrip().startswith("#")]

    def test_one_source_per_topic_and_the_event_trigger(self):
        text = campaign.render(["/sensorlink/wall_left/thermal", "/sensorlink/wall_mid/thermal"], "thermal_alert")
        self.assertEqual(
            self.body(text),
            [
                "version: 1",
                "name: thermal-wall-alerts",
                "sources:",
                "  - ros2: /sensorlink/wall_left/thermal",
                "  - ros2: /sensorlink/wall_mid/thermal",
                "capture:",
                "  buffer: 5s",
                "  after_trigger: 5s",
                "  triggers:",
                "    - event: thermal_alert",
                "upload:",
                "  when: manual",
                "export:",
                "  annotation: cvat",
            ],
        )
        self.assertTrue(text.endswith("\n"))
        self.assertNotIn("simulated", text)

    def test_durations(self):
        self.assertEqual(campaign.duration(5), "5s")
        self.assertEqual(campaign.duration(0), "0s")
        self.assertEqual(campaign.duration(2.5), "2500ms")
        self.assertEqual(campaign.duration(86400.0), "86400s")
        body = self.body(campaign.render(["/a"], "e", buffer_seconds=0, after_seconds=0.25))
        self.assertIn("  buffer: 0s", body)
        self.assertIn("  after_trigger: 250ms", body)

    def test_values_yaml_would_misread_are_quoted(self):
        self.assertEqual(campaign.scalar("thermal_alert"), "thermal_alert")
        self.assertEqual(campaign.scalar("/sensorlink/a/b"), "/sensorlink/a/b")
        for risky in ("true", "No", "null", "123", "1.5", "oven: hot", "#1", "a b", "", "- x", "café"):
            quoted = campaign.scalar(risky)
            self.assertTrue(quoted.startswith('"') and quoted.endswith('"'), risky)
        self.assertEqual(campaign.scalar('say "hi"'), '"say \\"hi\\""')

    def test_what_cannot_be_a_campaign(self):
        for arguments, fragment in (
            (dict(topics=[]), "needs at least one source"),
            (dict(topics=["/a"], buffer_seconds=-1), "buffer must be between 0 and 300 seconds"),
            (dict(topics=["/a"], buffer_seconds=301), "buffer must be"),
            (dict(topics=["/a"], after_seconds=0), "after must be more than 0"),
            (dict(topics=["/a"], after_seconds=90000), "after must be"),
        ):
            with self.assertRaises(campaign.CampaignError) as raised:
                campaign.render(arguments.pop("topics"), "e", **arguments)
            self.assertIn(fragment, str(raised.exception))

    def test_simulated_mode_is_said_in_the_file(self):
        self.assertIn("simulated mode", campaign.render(["/sensorlink/sim_1/thermal"], "e", simulated=True))


class FakeSource:
    error = None


class FakeEmitter:
    event_name = "oven_too_hot"

    def emit(self, alert):
        return app.WENDY_DATA_UNAVAILABLE


class Endpoint(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.hub = sensors.SensorHub(stale_after=3.0)
        self.wall = app.ThermalWall("ros2", self.hub, FakeSource(), Store(self.tmp.name), FakeEmitter(), campaign_name="oven-watch")

    def get(self, query=""):
        status, content_type, body = self.wall.handle("GET", "/api/campaign.yaml", b"", query)
        return status, content_type, body.decode()

    def test_no_sensors_no_campaign(self):
        status, content_type, text = self.get()
        self.assertEqual((status, content_type), (409, app.TEXT))
        self.assertIn("no temperature sensor yet", text)

    def test_the_sensors_the_wall_sees(self):
        self.hub.ingest_image("/sensorlink/b/thermal", "16SC1", 1, 1, 2, False, struct.pack("<h", 1000))
        self.hub.ingest_scalar("/sensorlink/a/chip_temperature", 40.0)
        self.hub.announce("/sensorlink/c/thermal")  # seen, no reading yet
        self.hub.ingest_image("/thermal/s_1/preview", "rgb8", 1, 1, 3, False, b"\x00" * 3)  # a picture
        self.hub.ingest_image("/thermal/s_1/temperature", "mono16", 1, 1, 2, False, b"\x00" * 2)  # not decodable
        status, content_type, text = self.get("buffer=3&after=12.5")
        self.assertEqual((status, content_type), (200, app.YAML))
        sources = [line.strip() for line in text.splitlines() if line.strip().startswith("- ros2:")]
        self.assertEqual(sources, ["- ros2: /sensorlink/a/chip_temperature", "- ros2: /sensorlink/b/thermal", "- ros2: /sensorlink/c/thermal"])
        self.assertIn("name: oven-watch", text)
        self.assertIn("    - event: oven_too_hot", text)
        self.assertIn("  buffer: 3s", text)
        self.assertIn("  after_trigger: 12500ms", text)

    def test_defaults_are_five_and_five(self):
        self.hub.announce("/sensorlink/a/thermal")
        text = self.get()[2]
        self.assertIn("  buffer: 5s", text)
        self.assertIn("  after_trigger: 5s", text)

    def test_bad_parameters(self):
        self.hub.announce("/sensorlink/a/thermal")
        for query, fragment in (
            ("buffer=lots", "buffer must be a number of seconds"),
            ("after=nan", "after must be a number of seconds"),
            ("after=0", "after must be more than 0"),
            ("buffer=999", "buffer must be between"),
            ("pre=5", "unknown parameter: pre"),
        ):
            status, content_type, text = self.get(query)
            self.assertEqual((status, content_type), (400, app.TEXT), query)
            self.assertIn(fragment, text)
        self.assertEqual(self.wall.handle("POST", "/api/campaign.yaml")[0], 405)


if __name__ == "__main__":
    unittest.main()
