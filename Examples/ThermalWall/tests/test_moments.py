import json
import os
import shutil
import struct
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))

import app
import decode
import moments
import sensors
from store import Store

FIXTURES = os.path.join(os.path.dirname(os.path.abspath(__file__)), "fixtures")
MID = "/sensorlink/wall_mid/thermal"
HOT = "/sensorlink/sim_2/thermal"


class FakeClock:
    def __init__(self, now=1000.0):
        self.now = now

    def __call__(self):
        return self.now


class FakeSource:
    error = None


class FakeEmitter:
    event_name = "thermal_alert"

    def emit(self, alert):
        return app.WENDY_DATA_UNAVAILABLE


class FakeFetcher:
    def status(self):
        return {"ok": False, "text": "Could not list the episodes of hub: device is offline", "device": "hub"}


class FakeTrack:
    def __init__(self, topic, times, encoding="16SC1", fail=None):
        self.id = topic
        self.times = list(times)
        self._encoding = encoding
        self._fail = fail

    def encoding(self):
        return self._encoding

    def reading(self, index):
        if self._fail:
            raise self._fail
        return self._encoding, 2, 1, [20.0 + index, 21.04]


def name_of(topic):
    return sensors.default_name(topic)


class NearestTrigger(unittest.TestCase):
    def test_everything_fits(self):
        self.assertEqual(moments.nearest_trigger([-1.0, 0.0, 1.0], 5), [0, 1, 2])

    def test_half_before_half_after(self):
        times = [t / 10 for t in range(-50, 50)]  # -5.0 .. 4.9
        kept = moments.nearest_trigger(times, 20)
        self.assertEqual([times[i] for i in kept], [t / 10 for t in range(-10, 10)])

    def test_a_short_side_leaves_its_share_to_the_other(self):
        times = [-0.2, -0.1] + [t / 10 for t in range(0, 50)]
        kept = moments.nearest_trigger(times, 10)
        self.assertEqual([times[i] for i in kept], [-0.2, -0.1, 0.0, 0.1, 0.2, 0.3, 0.4, 0.5, 0.6, 0.7])
        only_before = [-3.0, -2.0, -1.0]
        self.assertEqual(moments.nearest_trigger(only_before, 2), [1, 2])


class Detail(unittest.TestCase):
    def build(self, tracks, **options):
        by_topic = {track.id: track for track in tracks}
        summary = moments.summary("m1", moments.KIND_EPISODE, by_topic, 1796259149.6, "thermal-wall-alerts", "event:thermal_alert", None, False)
        return moments.detail(summary, by_topic, name_of, tracks[0].id, [], {}, **options)

    def test_per_reading_grids_and_statistics(self):
        out = self.build([FakeTrack("/sensorlink/a/thermal", [-0.5, 0.0, 0.5])])
        (sensor,) = out["sensors"]
        self.assertEqual(sensor["name"], "a · thermal")
        self.assertEqual(sensor["times"], [-0.5, 0.0, 0.5])
        self.assertEqual(sensor["grids"], [[20.0, 21.0], [21.0, 21.0], [22.0, 21.0]])
        self.assertEqual(sensor["max"], [21.0, 21.0, 22.0])
        self.assertEqual(sensor["min"], [20.0, 21.0, 21.0])
        self.assertEqual(sensor["hot"], [[1, 0], [1, 0], [0, 0]])
        self.assertEqual((sensor["width"], sensor["height"], sensor["encoding"]), (2, 1, "16SC1"))
        self.assertTrue(sensor["is_trigger"])
        self.assertIsNone(sensor["timing"])  # no /timing: say nothing
        self.assertIsNone(out["capped"])
        self.assertEqual((out["before_seconds"], out["after_seconds"]), (0.5, 0.5))

    def test_a_long_moment_is_capped_around_the_trigger_and_says_so(self):
        times = [t / 10 for t in range(-300, 300)]
        out = self.build([FakeTrack("/s/a", times), FakeTrack("/s/b", times)], max_readings=80)
        for sensor in out["sensors"]:
            self.assertEqual(len(sensor["times"]), 40)
            self.assertEqual(len(sensor["grids"]), 40)
            self.assertEqual((sensor["times"][0], sensor["times"][-1]), (-2.0, 1.9))
            self.assertEqual(sensor["readings"], 600)
        self.assertIn("It shows the 40 readings of each sensor nearest the trigger, from -2.0 s to +1.9 s", out["capped"])
        self.assertIn("the recording runs from -30.0 s to +29.9 s with up to 600 readings a sensor", out["capped"])

    def test_an_unsupported_format_shows_no_numbers(self):
        out = self.build([FakeTrack("/thermal/s_1/temperature", [0.0, 0.1], "mono16", fail=decode.UnsupportedEncoding("mono16"))])
        (sensor,) = out["sensors"]
        self.assertEqual((sensor["status"], sensor["detail"]), ("unsupported", "unsupported format mono16"))
        self.assertEqual((sensor["times"], sensor["grids"], sensor["max"]), ([], [], []))
        self.assertEqual(sensor["readings"], 2)

    def test_readings_that_cannot_be_decoded(self):
        out = self.build([FakeTrack("/s/a", [0.0, 0.1], fail=decode.MalformedFrame("short"))])
        self.assertEqual(out["sensors"][0]["status"], "malformed")

    def test_a_preview_picture_is_left_out_beside_a_temperature_topic(self):
        out = self.build([FakeTrack("/thermal/s_1/temperature", [0.0]), FakeTrack("/thermal/s_1/preview", [0.0], "rgb8")])
        self.assertEqual([s["id"] for s in out["sensors"]], ["/thermal/s_1/temperature"])


class Library(unittest.TestCase):
    def test_summaries_of_both_fixtures(self):
        library = moments.EpisodeLibrary(FIXTURES)
        by_id = {s["id"]: s for s in library.summaries()}
        self.assertEqual(sorted(by_id), ["episode-from-trigger", "episode-with-preroll"])
        late = by_id["episode-from-trigger"]
        self.assertEqual((late["kind"], late["campaign"], late["trigger_reason"]), ("episode", "thermal-wall-alerts", "event:thermal_alert"))
        self.assertEqual(late["before_seconds"], 0.0)
        self.assertTrue(late["starts_at_trigger"])
        self.assertEqual([s["readings"] for s in late["sensors"]], [40, 40, 40])
        early = by_id["episode-with-preroll"]
        self.assertAlmostEqual(early["before_seconds"], 3.05, delta=0.1)
        self.assertFalse(early["starts_at_trigger"])

    def test_a_new_download_appears_and_a_removed_one_goes(self):
        with tempfile.TemporaryDirectory() as root:
            library = moments.EpisodeLibrary(root)
            self.assertEqual(library.summaries(), [])
            shutil.copytree(os.path.join(FIXTURES, "episode-with-preroll"), os.path.join(root, "20261203T005229Z-2fe4"))
            self.assertEqual([s["id"] for s in library.summaries()], ["20261203T005229Z-2fe4"])
            self.assertIsNotNone(library.load("20261203T005229Z-2fe4"))
            shutil.rmtree(os.path.join(root, "20261203T005229Z-2fe4"))
            self.assertEqual(library.summaries(), [])
            self.assertIsNone(library.load("20261203T005229Z-2fe4"))

    def test_no_directory_no_moments(self):
        self.assertEqual(moments.EpisodeLibrary(None).summaries(), [])
        self.assertEqual(moments.EpisodeLibrary("/nonexistent/episodes").summaries(), [])


class MomentsApi(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.hub = sensors.SensorHub(stale_after=3.0)
        self.wall = app.ThermalWall(
            "none", self.hub, FakeSource(), Store(self.tmp.name), FakeEmitter(), library=moments.EpisodeLibrary(FIXTURES), fetcher=FakeFetcher()
        )

    def get(self, path):
        status, content_type, body = self.wall.handle("GET", path)
        return status, (json.loads(body) if content_type == app.JSON else body.decode())

    def test_the_list_newest_first_with_the_fetch_status(self):
        status, listing = self.get("/api/moments")
        self.assertEqual(status, 200)
        self.assertEqual(listing["mode"], "none")
        self.assertEqual(listing["episodes_dir"], FIXTURES)
        self.assertEqual(listing["fetch"]["text"], "Could not list the episodes of hub: device is offline")
        self.assertEqual([m["id"] for m in listing["moments"]], ["episode-with-preroll", "episode-from-trigger"])
        first = listing["moments"][0]
        self.assertEqual(first["kind"], "episode")
        self.assertIsNone(first["label"])
        self.assertEqual([s["name"] for s in first["sensors"]], ["wall_left · thermal", "wall_mid · thermal", "wall_right · thermal"])
        self.assertGreater(first["trigger_time"], listing["moments"][1]["trigger_time"])

    def test_the_replay_of_an_episode_with_readings_before_the_trigger(self):
        status, moment = self.get("/api/moments/episode-with-preroll")
        self.assertEqual(status, 200)
        self.assertEqual(moment["trigger_sensor"], MID)
        self.assertIsNone(moment["note"])
        self.assertIsNone(moment["capped"])
        self.assertEqual(moment["events"][0]["name"], "thermal_alert")
        self.assertEqual(moment["events"][0]["attributes"]["sensor_id"], MID)
        by_id = {s["id"]: s for s in moment["sensors"]}
        mid = by_id[MID]
        self.assertTrue(mid["is_trigger"])
        self.assertFalse(by_id["/sensorlink/wall_left/thermal"]["is_trigger"])
        self.assertEqual((mid["width"], mid["height"], mid["encoding"], len(mid["times"])), (32, 24, "16SC1", 40))
        self.assertLess(mid["times"][0], -2.9)
        self.assertEqual(len(mid["grids"][0]), 768)
        self.assertEqual(len(mid["max"]), 40)
        self.assertGreater(max(mid["max"]), 120)  # the flame
        self.assertIn("placed by clock echo, within", by_id["/sensorlink/wall_left/thermal"]["timing"]["text"])
        self.assertIn("placed by arrival estimate", mid["timing"]["text"])
        self.assertIn("stamped on arrival", by_id["/sensorlink/wall_right/thermal"]["timing"]["text"])

    def test_an_episode_that_starts_at_the_trigger_says_so(self):
        moment = self.get("/api/moments/episode-from-trigger")[1]
        self.assertEqual(moment["note"], "This episode starts at the trigger: the device's agent kept no buffer for these sensors.")
        self.assertTrue(moment["starts_at_trigger"])
        self.assertGreater(min(s["times"][0] for s in moment["sensors"]), 0)

    def test_a_sensor_seen_only_in_a_moment_can_be_named(self):
        status = self.wall.handle("PUT", "/api/sensors/name", json.dumps({"id": MID, "name": "Lighter cam"}).encode())[0]
        self.assertEqual(status, 200)
        sensor = self.get("/api/moments/episode-with-preroll")[1]["sensors"][1]
        self.assertEqual((sensor["name"], sensor["default_name"]), ("Lighter cam", "wall_mid \u00b7 thermal"))
        self.assertEqual(self.get("/api/moments")[1]["moments"][0]["sensors"][1]["name"], "Lighter cam")
        self.assertEqual(self.wall.handle("PUT", "/api/sensors/name", json.dumps({"id": "/nowhere", "name": "x"}).encode())[0], 404)

    def test_unknown_and_invalid_ids(self):
        self.assertEqual(self.get("/api/moments/nope")[0], 404)
        self.assertEqual(self.get("/api/moments/..%2Fetc")[0], 400)
        self.assertEqual(self.wall.handle("POST", "/api/moments")[0], 405)

    def test_state_says_there_is_no_live_source(self):
        state = self.get("/api/state")[1]
        self.assertEqual((state["mode"], state["sensors"], state["source_error"]), ("none", [], None))


def grid(*celsius):
    return struct.pack(f"<{len(celsius)}h", *(int(round(c * 50)) for c in celsius))


class SimulatedMoments(unittest.TestCase):
    """Rehearsal without a device: a fired rule keeps the simulator's frames."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.clock = FakeClock()
        self.hub = sensors.SensorHub(stale_after=3.0, clock=self.clock)
        self.recorder = moments.SimMomentRecorder(before=2.0, after=1.0)
        self.wall = app.ThermalWall(
            "sim", self.hub, FakeSource(), Store(self.tmp.name), FakeEmitter(), clock=self.clock, wall_clock=lambda: 5000.0 + self.clock.now, recorder=self.recorder
        )
        rule = {"sensor": "*", "metric": "max", "comparison": "above", "threshold": 30, "hold_seconds": 0, "recipient": "Dana"}
        self.wall.handle("POST", "/api/rules", json.dumps(rule).encode())

    def frame(self, hot):
        """One simulator frame for two sensors, then one step of the app."""
        self.hub.ingest_image("/sensorlink/sim_1/thermal", "16SC1", 2, 1, 4, False, grid(20, 21))
        self.hub.ingest_image(HOT, "16SC1", 2, 1, 4, False, grid(20, hot))
        self.wall.tick()
        self.clock.now += 0.25

    def get(self, path):
        status, content_type, body = self.wall.handle("GET", path)
        return status, (json.loads(body) if content_type == app.JSON else body.decode())

    def test_a_fired_rule_keeps_a_simulated_moment(self):
        for _ in range(20):  # five quiet seconds: more than the buffer keeps
            self.frame(22)
        with self.assertLogs("thermalwall", level="INFO"):
            self.frame(35)  # the rule fires on this frame
        alert = self.get("/api/state")[1]["alerts"][0]
        self.assertEqual((alert["moment_id"], alert["moment_ready"]), ("sim-1", False))
        self.assertEqual(self.get("/api/moments")[1]["moments"], [])  # still recording what comes after
        for _ in range(6):
            self.frame(36)

        alert = self.get("/api/state")[1]["alerts"][0]
        self.assertTrue(alert["moment_ready"])
        (listed,) = self.get("/api/moments")[1]["moments"]
        self.assertEqual((listed["id"], listed["kind"]), ("sim-1", "simulated"))
        self.assertEqual(listed["label"], "simulated moment, not a Wendy Data episode")
        self.assertEqual(listed["trigger_reason"], "If the maximum of any sensor is above 30.0 °C, alert Dana")
        self.assertEqual(listed["campaign"], "")
        self.assertEqual(listed["trigger_time"], 5000.0 + 1005.0)
        self.assertEqual((listed["before_seconds"], listed["after_seconds"]), (2.0, 1.0))

        moment = self.get("/api/moments/sim-1")[1]
        self.assertEqual(moment["trigger_sensor"], HOT)
        self.assertIsNone(moment["note"])
        hot = {s["id"]: s for s in moment["sensors"]}[HOT]
        self.assertTrue(hot["is_trigger"])
        self.assertIsNone(hot["timing"])
        self.assertEqual(hot["times"], [-2.0, -1.75, -1.5, -1.25, -1.0, -0.75, -0.5, -0.25, 0.0, 0.25, 0.5, 0.75, 1.0])
        self.assertEqual(hot["max"], [22.0] * 8 + [35.0] + [36.0] * 4)
        self.assertEqual(hot["grids"][8], [20.0, 35.0])
        self.assertEqual(moment["events"][0]["attributes"]["sensor_id"], HOT)

    def test_live_mode_keeps_no_simulated_moments(self):
        wall = app.ThermalWall("ros2", self.hub, FakeSource(), Store(self.tmp.name), FakeEmitter(), clock=self.clock)
        self.hub.ingest_image(HOT, "16SC1", 2, 1, 4, False, grid(20, 40))
        with self.assertLogs("thermalwall", level="INFO"):
            wall.tick()
        status, _, body = wall.handle("GET", "/api/state")
        alert = json.loads(body)["alerts"][0]
        self.assertEqual((alert["moment_id"], alert["moment_ready"]), (None, False))


if __name__ == "__main__":
    unittest.main()
