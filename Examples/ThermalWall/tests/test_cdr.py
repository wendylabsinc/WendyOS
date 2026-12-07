import os
import struct
import sys
import unittest

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import cdr
import mcapfile
import support_mcap as build

FIXTURES = os.path.join(os.path.dirname(os.path.abspath(__file__)), "fixtures")
BAG = "ros2/ros2_sensorlink_domain-0/ros2_sensorlink_domain-0_0.mcap"


class AgentMessages(unittest.TestCase):
    """Bytes the agent's own CDR encoders produced."""

    @classmethod
    def setUpClass(cls):
        cls.messages = mcapfile.read(os.path.join(FIXTURES, "episode-with-preroll", BAG)).messages

    def of(self, topic):
        return [m for m in self.messages if m.channel.topic == topic]

    def test_thermal_grid_image(self):
        message = self.of("/sensorlink/wall_mid/thermal")[0]
        image = cdr.decode_image(message.data)
        self.assertEqual((image["width"], image["height"], image["encoding"], image["step"], image["is_bigendian"]), (32, 24, "16SC1", 64, False))
        self.assertEqual(image["frame_id"], "sensorlink/wall_mid/thermal")
        self.assertEqual(len(image["data"]), 32 * 24 * 2)
        # The header stamp is the time the reading was taken, as the bag's publish time is.
        self.assertEqual(image["stamp_nanos"], message.publish_time)
        first = struct.unpack_from("<h", image["data"])[0] / 50
        self.assertTrue(15 < first < 40, first)

    def test_timing_of_a_board_that_answers_clock_echoes(self):
        status = cdr.decode_diagnostic_array(self.of("/sensorlink/wall_left/thermal/timing")[-1].data)["status"][0]
        self.assertEqual(status["name"], "/sensorlink/wall_left/thermal")
        self.assertEqual(status["level"], 0)
        values = status["values"]
        self.assertEqual(values["mapping_method"], "two_way_echo")
        self.assertEqual(values["confidence"], "source_reported")
        self.assertTrue(values["mapping_uncertainty_nanos"].isdigit())
        self.assertEqual(int(values["timestamp_uncertainty_nanos"]), 300_000 + int(values["mapping_uncertainty_nanos"]))

    def test_timing_of_the_other_two_boards(self):
        mid = cdr.decode_diagnostic_array(self.of("/sensorlink/wall_mid/thermal/timing")[0].data)["status"][0]["values"]
        self.assertEqual(mid["mapping_method"], "one_way_arrival")
        right = cdr.decode_diagnostic_array(self.of("/sensorlink/wall_right/thermal/timing")[0].data)["status"][0]
        self.assertNotIn("mapping_method", right["values"])
        self.assertEqual(right["values"]["native_clock_domain"], "AGENT_RECEIPT")
        self.assertEqual(right["values"]["timestamp_uncertainty_nanos"], "unbounded")
        self.assertEqual(right["level"], 1)


class HandBuilt(unittest.TestCase):
    def test_temperature_with_every_string_length(self):
        # The float is aligned to eight bytes whatever the frame id's length.
        for frame_id in ("", "a", "ab", "abc", "sensorlink/porch", "sensorlink/porch_board"):
            got = cdr.decode_temperature(build.cdr_temperature(36.6, frame_id))
            self.assertEqual((got["temperature"], got["variance"], got["frame_id"]), (36.6, 0.0, frame_id))
            self.assertEqual(got["stamp_nanos"], 10 * 10**9 + 5)

    def test_big_endian_messages(self):
        self.assertEqual(cdr.decode_temperature(build.cdr_temperature(-12.5, "x", order=">"))["temperature"], -12.5)
        image = cdr.decode_image(build.cdr_image("32FC1", 2, 1, struct.pack(">2f", 1.5, 2.5), order=">", bigendian=1))
        self.assertEqual((image["width"], image["height"], image["encoding"], image["is_bigendian"], image["step"]), (2, 1, "32FC1", True, 8))

    def test_image_layout(self):
        data = struct.pack("<4h", 1000, 1100, 1200, 1300)
        image = cdr.decode_image(build.cdr_image("16SC1", 2, 2, data, frame_id="sensorlink/a/thermal"))
        self.assertEqual(image["data"], data)
        self.assertEqual((image["width"], image["height"], image["step"]), (2, 2, 4))

    def test_bytes_that_are_not_the_message(self):
        with self.assertRaises(cdr.CdrError):
            cdr.decode_image(b"\x00\x01")
        with self.assertRaises(cdr.CdrError):
            cdr.decode_temperature(build.cdr_temperature(1.0)[:-3])
        with self.assertRaises(cdr.CdrError):
            cdr.decode_temperature(b"\x00\x07\x00\x00" + b"\x00" * 40)


if __name__ == "__main__":
    unittest.main()
