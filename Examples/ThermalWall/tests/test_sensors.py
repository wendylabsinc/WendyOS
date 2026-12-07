import os
import struct
import sys
import unittest

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))

import sensors


class FakeClock:
    def __init__(self):
        self.now = 100.0

    def __call__(self):
        return self.now


def grid_bytes(*celsius):
    return struct.pack(f"<{len(celsius)}h", *(int(round(c * 50)) for c in celsius))


class DefaultNames(unittest.TestCase):
    def test_a_paired_boards_channel_gives_source_and_channel(self):
        self.assertEqual(sensors.default_name("/sensorlink/porch_board/thermal"), "porch_board · thermal")
        self.assertEqual(sensors.default_name("/sensorlink/porch_board/chip_temperature"), "porch_board · chip_temperature")

    def test_the_rule_goes_by_shape_not_by_the_root(self):
        self.assertEqual(sensors.default_name("/thermal/s_1a2b/temperature"), "s_1a2b · temperature")
        self.assertEqual(sensors.default_name("/any_root/a/b"), "a · b")

    def test_topics_of_another_shape_keep_their_path(self):
        self.assertEqual(sensors.default_name("/camera"), "camera")
        self.assertEqual(sensors.default_name("/sensorlink/board"), "sensorlink/board")
        self.assertEqual(sensors.default_name("/sensorlink/a/b/c"), "sensorlink/a/b/c")
        self.assertEqual(sensors.default_name("/sensorlink/porch_board/thermal/timing"), "sensorlink/porch_board/thermal/timing")


class Hub(unittest.TestCase):
    def setUp(self):
        self.clock = FakeClock()
        self.hub = sensors.SensorHub(stale_after=3.0, clock=self.clock)

    def test_a_grid_reading(self):
        self.hub.ingest_image("/sensorlink/a/thermal", "16SC1", 2, 2, 4, False, grid_bytes(20, 21, 31.5, 22))
        (view,) = self.hub.snapshot()
        self.assertEqual(view.status, sensors.STATUS_OK)
        self.assertEqual(view.values, [20.0, 21.0, 31.5, 22.0])
        self.assertEqual(view.stats["max"], 31.5)
        self.assertEqual(view.stats["hot"], (0, 1))
        self.assertTrue(view.usable)

    def test_unsupported_format_shows_no_numbers(self):
        self.hub.ingest_image("/thermal/s_1/temperature", "mono16", 2, 2, 4, False, b"\x00" * 8)
        (view,) = self.hub.snapshot()
        self.assertEqual(view.status, sensors.STATUS_UNSUPPORTED)
        self.assertEqual(view.detail, "unsupported format mono16")
        self.assertIsNone(view.values)
        self.assertIsNone(view.stats)
        self.assertFalse(view.usable)

    def test_malformed_frame_shows_no_numbers(self):
        self.hub.ingest_image("/a/b", "16SC1", 32, 24, 64, False, b"\x00" * 10)
        (view,) = self.hub.snapshot()
        self.assertEqual(view.status, sensors.STATUS_MALFORMED)
        self.assertIsNone(view.values)
        self.assertFalse(view.usable)

    def test_scalar_temperature_is_a_grid_of_one(self):
        self.hub.ingest_scalar("/sensorlink/a/chip_temperature", 41.25)
        (view,) = self.hub.snapshot()
        self.assertEqual((view.width, view.height, view.values), (1, 1, [41.25]))
        self.assertEqual(view.stats["max"], 41.25)

    def test_stale_after_a_few_seconds_without_frames(self):
        self.hub.ingest_scalar("/t", 20.0)
        self.clock.now += 2.9
        self.assertFalse(self.hub.snapshot()[0].stale)
        self.clock.now += 0.2
        view = self.hub.snapshot()[0]
        self.assertTrue(view.stale)
        self.assertFalse(view.usable)
        self.assertAlmostEqual(view.age, 3.1)

    def test_announced_topic_waits_for_its_first_reading(self):
        self.hub.announce("/sensorlink/a/thermal")
        view = self.hub.snapshot()[0]
        self.assertEqual(view.status, sensors.STATUS_WAITING)
        self.assertFalse(view.usable)

    def test_retain_drops_vanished_topics(self):
        for topic in ("/a/x", "/b/x", "/c/x"):
            self.hub.ingest_scalar(topic, 20.0)
        self.hub.retain(["/a/x", "/c/x"])
        self.assertEqual([v.id for v in self.hub.snapshot()], ["/a/x", "/c/x"])
        self.hub.remove("/a/x")
        self.assertEqual([v.id for v in self.hub.snapshot()], ["/c/x"])

    def test_wall_order_counts_numbers_by_value(self):
        for index in (10, 2, 1, 11):
            self.hub.announce(f"/sensorlink/board_{index}/thermal")
        self.hub.announce("/sensorlink/attic/thermal")
        self.assertEqual(
            [v.id.split("/")[2] for v in self.hub.snapshot()],
            ["attic", "board_1", "board_2", "board_10", "board_11"],
        )

    def test_preview_picture_is_hidden_beside_a_temperature_topic(self):
        self.hub.ingest_image("/thermal/s_1/preview", "rgb8", 2, 2, 6, False, b"\x00" * 12)
        self.hub.announce("/thermal/s_1/temperature")
        self.assertEqual([v.id for v in self.hub.snapshot()], ["/thermal/s_1/temperature"])

    def test_preview_picture_alone_is_an_unsupported_tile(self):
        self.hub.ingest_image("/thermal/s_1/preview", "bgr8", 2, 2, 6, False, b"\x00" * 12)
        self.hub.ingest_image("/thermal/s_2/temperature", "16SC1", 1, 1, 2, False, grid_bytes(20))
        views = {v.id: v for v in self.hub.snapshot()}
        self.assertEqual(views["/thermal/s_1/preview"].detail, "unsupported format bgr8")
        self.assertIn("/thermal/s_2/temperature", views)

    def test_two_pictures_do_not_hide_each_other(self):
        self.hub.ingest_image("/cam/a", "rgb8", 1, 1, 3, False, b"\x00" * 3)
        self.hub.ingest_image("/cam/b", "rgb8", 1, 1, 3, False, b"\x00" * 3)
        self.assertEqual(len(self.hub.snapshot()), 2)


if __name__ == "__main__":
    unittest.main()
