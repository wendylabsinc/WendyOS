import array
import os
import struct
import sys
import unittest

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))

import sensors
from sources import ros2, sim


class FakeImage:
    """The fields of a sensor_msgs/msg/Image, as rclpy hands them over."""

    def __init__(self, encoding, width, height, step, data, is_bigendian=0):
        self.encoding = encoding
        self.width = width
        self.height = height
        self.step = step
        self.is_bigendian = is_bigendian
        self.data = array.array("B", data)  # rclpy delivers uint8[] as an array


class FakeTemperature:
    def __init__(self, temperature):
        self.temperature = temperature
        self.variance = 0.0


class ImportSafety(unittest.TestCase):
    def test_importing_the_module_does_not_import_rclpy(self):
        self.assertNotIn("rclpy", sys.modules)

    def test_without_rclpy_the_source_reports_an_error_and_no_data(self):
        hub = sensors.SensorHub(stale_after=3.0)
        source = ros2.Ros2Source(hub, env=DEVICE_ENV)
        saved = sys.modules.get("rclpy", KeyError)
        sys.modules["rclpy"] = None  # makes `import rclpy` raise ImportError
        try:
            with self.assertLogs("thermalwall.ros2", level="INFO") as logs:
                source.start()
                source.stop()
        finally:
            if saved is KeyError:
                del sys.modules["rclpy"]
            else:
                sys.modules["rclpy"] = saved
        self.assertIn("ROS 2 is not available", source.error)
        self.assertIn("No sensor data is shown", source.error)
        self.assertEqual(hub.snapshot(), [])  # never falls back to simulated data
        # The start is announced before anything can fail, and the failure
        # carries its traceback.
        self.assertIn(
            "ROS 2 source starting: middleware rmw_fastrtps_cpp, domain 42, discovery this device only", logs.output[0]
        )
        failure = next(record for record in logs.records if record.levelname == "ERROR")
        self.assertIsNotNone(failure.exc_info)
        self.assertEqual(source.graph["read_at"], None)


# What the agent injects for an app of ROS 2 scope "device".
DEVICE_ENV = {
    "ROS_DOMAIN_ID": "42",
    "RMW_IMPLEMENTATION": "rmw_fastrtps_cpp",
    "ROS_LOCALHOST_ONLY": "1",
    "ROS_AUTOMATIC_DISCOVERY_RANGE": "LOCALHOST",
    "ROS_DISTRO": "humble",
}

# The graph an app sees when the agent publishes one paired board into it:
# the board's two channels, the timing topic that goes with each, a channel of
# a schema the agent publishes as bytes, and the two topics every node has.
GRAPH = [
    ("/sensorlink/porch_board/thermal", ["sensor_msgs/msg/Image"]),
    ("/sensorlink/porch_board/thermal/timing", ["diagnostic_msgs/msg/DiagnosticArray"]),
    ("/sensorlink/porch_board/chip_temperature", ["sensor_msgs/msg/Temperature"]),
    ("/sensorlink/porch_board/chip_temperature/timing", ["diagnostic_msgs/msg/DiagnosticArray"]),
    ("/sensorlink/porch_board/raw", ["std_msgs/msg/UInt8MultiArray"]),
    ("/rosout", ["rcl_interfaces/msg/Log"]),
    ("/parameter_events", ["rcl_interfaces/msg/ParameterEvent"]),
]
OWN = {"/rosout", "/parameter_events"}


def foreign(topic):
    return 0 if topic in OWN else 1


class SelectTopics(unittest.TestCase):
    GRAPH = GRAPH

    def test_selects_by_message_type_not_by_name(self):
        selected = ros2.select_topics(self.GRAPH, lambda topic: 1)
        self.assertEqual(
            selected,
            {
                "/sensorlink/porch_board/thermal": ros2.IMAGE_TYPE,
                "/sensorlink/porch_board/chip_temperature": ros2.TEMPERATURE_TYPE,
            },
        )
        other = [("/any/name/at/all", ["sensor_msgs/msg/Image"]), ("/t", ["sensor_msgs/msg/Temperature"])]
        self.assertEqual(len(ros2.select_topics(other, lambda topic: 1)), 2)

    def test_a_topic_without_a_publisher_is_a_sensor_that_left(self):
        counts = {"/sensorlink/porch_board/thermal": 0}
        selected = ros2.select_topics(self.GRAPH, lambda topic: counts.get(topic, 1))
        self.assertNotIn("/sensorlink/porch_board/thermal", selected)
        self.assertEqual(len(selected), 1)

    def test_a_topic_with_several_types(self):
        graph = [("/mixed", ["std_msgs/msg/String", "sensor_msgs/msg/Temperature"])]
        self.assertEqual(ros2.select_topics(graph, lambda topic: 2), {"/mixed": ros2.TEMPERATURE_TYPE})

    def test_empty_graph(self):
        self.assertEqual(ros2.select_topics([], lambda topic: 1), {})


class ClassifyTopics(unittest.TestCase):
    def test_every_topic_gets_a_decision_and_a_reason(self):
        counts = {"/sensorlink/porch_board/chip_temperature": 0}
        decisions = ros2.classify_topics(GRAPH, lambda topic: counts.get(topic, 1), foreign)
        self.assertEqual([d.topic for d in decisions], sorted(topic for topic, _ in GRAPH))
        by_topic = {d.topic: d for d in decisions}
        self.assertEqual(
            {topic: (d.taken, d.reason, d.foreign) for topic, d in by_topic.items()},
            {
                "/sensorlink/porch_board/thermal": (True, ros2.REASON_SENSOR, True),
                "/sensorlink/porch_board/thermal/timing": (False, ros2.REASON_OTHER_TYPE, True),
                "/sensorlink/porch_board/chip_temperature": (False, ros2.REASON_NO_PUBLISHER, True),
                "/sensorlink/porch_board/chip_temperature/timing": (False, ros2.REASON_OTHER_TYPE, True),
                "/sensorlink/porch_board/raw": (False, ros2.REASON_OTHER_TYPE, True),
                "/rosout": (False, ros2.REASON_OWN, False),
                "/parameter_events": (False, ros2.REASON_OWN, False),
            },
        )
        self.assertEqual(by_topic["/sensorlink/porch_board/thermal"].sensor_type, ros2.IMAGE_TYPE)

    def test_one_line_per_topic_says_what_was_done_and_why(self):
        decisions = ros2.classify_topics(GRAPH, lambda topic: 1, foreign)
        lines = {d.topic: d.line() for d in decisions}
        self.assertEqual(lines["/sensorlink/porch_board/thermal"], "sensor  /sensorlink/porch_board/thermal (sensor_msgs/msg/Image)")
        self.assertEqual(
            lines["/sensorlink/porch_board/raw"],
            "ignored /sensorlink/porch_board/raw (std_msgs/msg/UInt8MultiArray): not a sensor type",
        )
        self.assertEqual(lines["/rosout"], "ignored /rosout (rcl_interfaces/msg/Log): only this app's own endpoints")

    def test_counts_leave_out_the_apps_own_topics(self):
        decisions = ros2.classify_topics(GRAPH, lambda topic: 1, foreign)
        self.assertEqual(ros2.graph_counts(decisions), {"topics": 5, "sensors": 2})
        alone = ros2.classify_topics(GRAPH[-2:], lambda topic: 1, foreign)
        self.assertEqual(ros2.graph_counts(alone), {"topics": 0, "sensors": 0})


class Observability(unittest.TestCase):
    def setUp(self):
        self.source = ros2.Ros2Source(sensors.SensorHub(stale_after=3.0), env=DEVICE_ENV, wall_clock=lambda: 1234.5)

    def test_settings_come_from_the_environment(self):
        settings = ros2.discovery_settings(DEVICE_ENV)
        self.assertEqual(
            (settings["middleware"], settings["domain"], settings["localhost_only"], settings["scope"]),
            ("rmw_fastrtps_cpp", "42", True, "this device only"),
        )
        bare = ros2.discovery_settings({})
        self.assertEqual((bare["domain"], bare["localhost_only"], bare["scope"]), ("0", False, "the device's networks"))
        self.assertEqual(bare["ROS_LOCALHOST_ONLY"], "not set")

    def test_graph_before_the_first_reading(self):
        self.assertEqual(
            self.source.graph,
            {"topics": 0, "sensors": 0, "read_at": None, "domain": "42", "middleware": "rmw_fastrtps_cpp", "localhost_only": True},
        )

    def test_an_empty_graph_is_said_out_loud(self):
        alone = ros2.classify_topics(GRAPH[-2:], lambda topic: 1, foreign)
        with self.assertLogs("thermalwall.ros2", level="INFO") as logs:
            self.source.note_graph(alone)
        self.assertEqual(len(logs.output), 3)  # the summary and the app's own two topics
        self.assertIn("ROS 2 graph: no topic from any other participant", logs.output[0])
        self.assertIn("domain 42, rmw_fastrtps_cpp, this device only", logs.output[0])
        self.assertEqual(self.source.graph["topics"], 0)
        self.assertEqual(self.source.graph["read_at"], 1234.5)

    def test_a_graph_without_a_sensor_lists_what_was_ignored(self):
        graph = [topic for topic in GRAPH if "timing" in topic[0] or topic[0] in OWN]
        with self.assertLogs("thermalwall.ros2", level="INFO") as logs:
            self.source.note_graph(ros2.classify_topics(graph, lambda topic: 1, foreign))
        self.assertIn("2 topics from other participants", logs.output[0])
        self.assertIn("0 taken as sensors, 2 ignored; this app's own besides: 2", logs.output[0])
        self.assertEqual(sum("not a sensor type" in line for line in logs.output), 2)
        self.assertEqual((self.source.graph["topics"], self.source.graph["sensors"]), (2, 0))

    def test_the_graph_is_logged_only_when_it_changes(self):
        decisions = ros2.classify_topics(GRAPH, lambda topic: 1, foreign)
        with self.assertLogs("thermalwall.ros2", level="INFO") as logs:
            self.source.note_graph(decisions)
            self.source.note_graph(ros2.classify_topics(GRAPH, lambda topic: 1, foreign))  # same graph, read again
            first = len(logs.output)
            self.source.note_graph(ros2.classify_topics(GRAPH[1:], lambda topic: 1, foreign))  # a sensor left
        self.assertEqual(first, 1 + len(GRAPH))
        self.assertEqual(len(logs.output), first + len(GRAPH))
        self.assertIn("5 topics from other participants", logs.output[0])
        self.assertIn("2 taken as sensors, 3 ignored", logs.output[0])
        self.assertEqual((self.source.graph["topics"], self.source.graph["sensors"]), (4, 1))

    def test_a_failed_reading_is_reported_and_clears_when_it_works_again(self):
        class Node:
            def __init__(self):
                self.fail = True

            def get_topic_names_and_types(self):
                if self.fail:
                    raise RuntimeError("graph not ready")
                return []

            def count_publishers(self, topic):
                return 0

        node = Node()
        with self.assertLogs("thermalwall.ros2", level="INFO") as logs:
            self.source._rescan_guarded(node, {}, {}, None)
            self.source._rescan_guarded(node, {}, {}, None)  # the same failure again: not logged twice
            failures = [record for record in logs.records if record.levelname == "ERROR"]
            self.assertEqual(len(failures), 1)
            self.assertIsNotNone(failures[0].exc_info)
            self.assertIn("Reading the ROS 2 graph failed (RuntimeError: graph not ready)", self.source.error)
            node.fail = False
            self.source._rescan_guarded(node, {}, {}, None)
        self.assertIsNone(self.source.error)
        self.assertIn("reading the ROS 2 graph works again", "\n".join(logs.output))


class MessageToFrame(unittest.TestCase):
    def test_image_fields(self):
        data = struct.pack("<4h", 1000, 1100, 1200, 1550)
        fields = ros2.image_fields(FakeImage("16SC1", 2, 2, 4, data))
        self.assertEqual(
            fields,
            {"encoding": "16SC1", "width": 2, "height": 2, "step": 4, "is_bigendian": False, "data": data},
        )
        self.assertIsInstance(fields["data"], bytes)

    def test_temperature(self):
        self.assertEqual(ros2.temperature_celsius(FakeTemperature(36.6)), 36.6)

    def test_deliver_an_agent_grid_into_the_hub(self):
        hub = sensors.SensorHub(stale_after=3.0)
        data = struct.pack("<768h", *([1050] * 767 + [1600]))
        ros2.deliver(hub, "/sensorlink/a/thermal", ros2.IMAGE_TYPE, FakeImage("16SC1", 32, 24, 64, data))
        (view,) = hub.snapshot()
        self.assertEqual(view.status, sensors.STATUS_OK)
        self.assertEqual((view.width, view.height), (32, 24))
        self.assertEqual(view.stats["min"], 21.0)
        self.assertEqual(view.stats["max"], 32.0)
        self.assertEqual(view.stats["hot"], (31, 23))

    def test_deliver_a_scalar_temperature(self):
        hub = sensors.SensorHub(stale_after=3.0)
        ros2.deliver(hub, "/sensorlink/a/chip_temperature", ros2.TEMPERATURE_TYPE, FakeTemperature(48.5))
        self.assertEqual(hub.snapshot()[0].values, [48.5])

    def test_deliver_an_unknown_encoding_is_not_decoded(self):
        hub = sensors.SensorHub(stale_after=3.0)
        ros2.deliver(hub, "/thermal/s_1/temperature", ros2.IMAGE_TYPE, FakeImage("mono16", 2, 1, 4, b"\x01\x02\x03\x04"))
        view = hub.snapshot()[0]
        self.assertEqual(view.detail, "unsupported format mono16")
        self.assertIsNone(view.values)


class Simulator(unittest.TestCase):
    def test_default_wall(self):
        hub = sensors.SensorHub(stale_after=3.0)
        source = sim.SimSource(hub)
        source.publish_once(0.0)
        views = hub.snapshot()
        self.assertEqual(len(views), 6)
        for view in views:
            self.assertEqual((view.status, view.width, view.height, view.encoding), (sensors.STATUS_OK, 32, 24, "16SC1"))
            self.assertEqual(len(view.values), 768)

    def test_sensor_count_is_configurable(self):
        hub = sensors.SensorHub(stale_after=3.0)
        sim.SimSource(hub, count=3).publish_once(0.0)
        self.assertEqual([v.id for v in hub.snapshot()], [sim.topic_for(i) for i in range(3)])

    def test_one_sensor_periodically_heats_past_30_and_the_others_do_not(self):
        hub = sensors.SensorHub(stale_after=1e9)
        source = sim.SimSource(hub, count=6)
        hottest = {}
        coolest_peak_of_hot = None
        for step in range(0, 81):  # two periods, one reading a second
            source.publish_once(float(step))
            for view in hub.snapshot():
                hottest[view.id] = max(hottest.get(view.id, -999.0), view.stats["max"])
            hot_now = hub.snapshot()[3].stats["max"]
            coolest_peak_of_hot = hot_now if coolest_peak_of_hot is None else min(coolest_peak_of_hot, hot_now)
        hot_topic = sim.topic_for(3)
        self.assertGreater(hottest[hot_topic], 33.0)
        self.assertLess(coolest_peak_of_hot, 30.0)  # it cools again, so a rule can rearm
        for topic, peak in hottest.items():
            if topic != hot_topic:
                self.assertLess(peak, 30.0, topic)

    def test_frames_are_packed_like_the_agent_packs_them(self):
        self.assertEqual(sim.encode_frame([30.0, -5.0, 21.02]), struct.pack("<3h", 1500, -250, 1051))


if __name__ == "__main__":
    unittest.main()
