import os
import sys
import unittest

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import mcapfile
import support_mcap as build

FIXTURES = os.path.join(os.path.dirname(os.path.abspath(__file__)), "fixtures")
BAG = "ros2/ros2_sensorlink_domain-0/ros2_sensorlink_domain-0_0.mcap"


class AgentBag(unittest.TestCase):
    """The file the agent's own recorder wrote."""

    def setUp(self):
        self.recording = mcapfile.read(os.path.join(FIXTURES, "episode-from-trigger", BAG))

    def test_header_and_completeness(self):
        self.assertEqual(self.recording.profile, "ros2")
        self.assertIn("wendy-agent", self.recording.library)
        self.assertFalse(self.recording.truncated)

    def test_channels_carry_their_schema(self):
        by_topic = {c.topic: c for c in self.recording.channels.values()}
        self.assertEqual(len(by_topic), 6)
        thermal = by_topic["/sensorlink/wall_mid/thermal"]
        self.assertEqual((thermal.schema_name, thermal.schema_encoding, thermal.message_encoding), ("sensor_msgs/msg/Image", "ros2msg", "cdr"))
        self.assertEqual(by_topic["/sensorlink/wall_mid/thermal/timing"].schema_name, "diagnostic_msgs/msg/DiagnosticArray")

    def test_every_message_is_read_with_both_times(self):
        self.assertEqual(len(self.recording.messages), 240)
        left = [m for m in self.recording.messages if m.channel.topic == "/sensorlink/wall_left/thermal"]
        self.assertEqual([m.sequence for m in left], list(range(40)))
        for message in left:
            # Taken about 40 ms before it arrived: the board's time, moved
            # onto the device's clock by the agent.
            self.assertAlmostEqual(message.log_time - message.publish_time, 40_000_000, delta=2_000_000)
            self.assertGreater(message.publish_time, 1_700_000_000 * 10**9)
            self.assertGreater(len(message.data), 1536)

    def test_a_file_cut_short_keeps_what_it_holds(self):
        with open(os.path.join(FIXTURES, "episode-from-trigger", BAG), "rb") as handle:
            whole = handle.read()
        cut = mcapfile.read(whole[: len(whole) // 2])
        self.assertTrue(cut.truncated)
        self.assertGreater(len(cut.messages), 0)
        self.assertLess(len(cut.messages), 240)


class HandBuilt(unittest.TestCase):
    RECORDS = build.schema(1, "sensor_msgs/msg/Temperature") + build.channel(7, 1, "/sensorlink/a/t") + build.message(7, 3, 2000, 1000, b"abc")

    def test_records_outside_a_chunk(self):
        recording = mcapfile.read(build.file(build.header(), self.RECORDS))
        (message,) = recording.messages
        self.assertEqual((message.channel.topic, message.sequence, message.log_time, message.publish_time, message.data), ("/sensorlink/a/t", 3, 2000, 1000, b"abc"))
        self.assertFalse(recording.truncated)

    def test_records_inside_an_uncompressed_chunk(self):
        recording = mcapfile.read(build.file(build.header(), build.chunk(self.RECORDS)))
        self.assertEqual(recording.messages[0].data, b"abc")
        self.assertEqual(recording.messages[0].channel.schema_name, "sensor_msgs/msg/Temperature")

    def test_a_compressed_chunk_is_named_not_guessed(self):
        for name in ("zstd", "lz4"):
            with self.assertRaises(mcapfile.UnsupportedCompression) as raised:
                mcapfile.read(build.file(build.header(), build.chunk(self.RECORDS, compression=name, stored=b"\x28\xb5\x2f\xfd")))
            self.assertEqual(raised.exception.name, name)
            self.assertEqual(str(raised.exception), f"unsupported compression {name}")

    def test_a_chunk_that_fails_its_checksum(self):
        with self.assertRaises(mcapfile.McapError):
            mcapfile.read(build.file(build.header(), build.chunk(self.RECORDS, crc=12345)))

    def test_not_an_mcap_file(self):
        with self.assertRaises(mcapfile.McapError):
            mcapfile.read(b"rosbag2 sqlite3 file, perhaps")

    def test_a_message_on_an_undeclared_channel(self):
        with self.assertRaises(mcapfile.McapError):
            mcapfile.read(build.file(build.header(), build.message(9, 0, 1, 1, b"x")))

    def test_the_summary_section_is_not_read_twice(self):
        # Schemas and channels are repeated after Data End; messages are not.
        data = build.MAGIC + build.header() + self.RECORDS + build.data_end() + self.RECORDS + build.footer() + build.MAGIC
        self.assertEqual(len(mcapfile.read(data).messages), 1)


if __name__ == "__main__":
    unittest.main()
