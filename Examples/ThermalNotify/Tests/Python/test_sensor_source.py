import array
import importlib.util
from pathlib import Path
import sys
from types import SimpleNamespace as NS
import unittest

spec = importlib.util.spec_from_file_location("sensor_source", Path(__file__).parents[2] / "Tools/sensor_source.py")
source = importlib.util.module_from_spec(spec)
spec.loader.exec_module(source)
TOPIC = "/wendy_device/tc001_max/temperature"
NOW = 1_800_000_000_000_000_000


def message(big=False, padding=0, fill=1250):
    values = array.array("h", [fill] * (256 * 192))
    values[0] = -32768
    values[9 * 256 + 12] = 3120  # 62.4 C
    if big != (sys.byteorder == "big"):
        values.byteswap()
    raw = values.tobytes()
    data = b"".join(raw[y * 512:(y + 1) * 512] + bytes(padding) for y in range(192))
    return NS(header=NS(stamp=NS(sec=NOW // 10**9, nanosec=0)), encoding="16SC1",
              width=256, height=192, step=512 + padding, is_bigendian=big, data=data)


class DecodeTests(unittest.TestCase):
    def test_real_wire_shape_endianness_and_stride(self):
        for big in (False, True):
            for padding in (0, 8):
                result = source.decode(message(big, padding), TOPIC, NOW)
                self.assertEqual((result["celsius"], result["x"], result["y"]), (62.4, 12, 9))
                self.assertEqual(result["stampNs"], NOW)

    def test_no_reading_is_not_cooling(self):
        msg = message()
        msg.data = b"\x00\x80" * (256 * 192)
        msg.is_bigendian = False
        with self.assertRaisesRegex(ValueError, "no valid"):
            source.decode(msg, TOPIC, NOW)

    def test_preview_and_wrong_grid_rejected(self):
        for field, value in (("encoding", "rgb8"), ("encoding", "mono16"),
                             ("width", 32), ("height", 24), ("step", 511), ("data", b"")):
            msg = message()
            setattr(msg, field, value)
            with self.assertRaises(ValueError):
                source.decode(msg, TOPIC, NOW)

    def test_stale_future_and_invalid_stamps(self):
        for age in (3_000_000_000, -3_000_000_000):
            with self.assertRaises(ValueError):
                source.decode(message(), TOPIC, NOW + age)
        msg = message()
        msg.header.stamp.nanosec = 1_000_000_000
        with self.assertRaises(ValueError):
            source.decode(msg, TOPIC, NOW)

    def test_impossible_celsius_rejected(self):
        with self.assertRaises(ValueError):
            source.decode(message(fill=-20000), TOPIC, NOW)


if __name__ == "__main__":
    unittest.main()
