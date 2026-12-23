import math
import os
import struct
import sys
import unittest

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))

import decode


class Decode16SC1(unittest.TestCase):
    def test_pixel_is_celsius_times_fifty(self):
        data = struct.pack("<4h", 1500, -250, 0, 1051)
        values = decode.decode_image("16SC1", 2, 2, 4, False, data)
        self.assertEqual(values, [30.0, -5.0, 0.0, 21.02])

    def test_big_endian_flag_is_honoured(self):
        data = struct.pack(">2h", 1500, 2000)
        self.assertEqual(decode.decode_image("16SC1", 2, 1, 4, True, data), [30.0, 40.0])

    def test_row_padding_is_skipped(self):
        row = lambda a, b: struct.pack("<2h", a, b) + b"\xff\xff"  # noqa: E731
        data = row(50, 100) + row(150, 200)
        self.assertEqual(decode.decode_image("16SC1", 2, 2, 6, False, data), [1.0, 2.0, 3.0, 4.0])

    def test_a_full_agent_grid(self):
        data = struct.pack("<768h", *range(768))
        values = decode.decode_image("16SC1", 32, 24, 64, False, data)
        self.assertEqual(len(values), 768)
        self.assertEqual(values[767], 767 / 50)


class Decode32FC1(unittest.TestCase):
    def test_float_is_celsius_as_is(self):
        data = struct.pack("<3f", 21.5, -3.25, 100.0)
        self.assertEqual(decode.decode_image("32FC1", 3, 1, 12, False, data), [21.5, -3.25, 100.0])

    def test_non_finite_pixels_become_none(self):
        data = struct.pack("<3f", math.nan, 20.0, math.inf)
        self.assertEqual(decode.decode_image("32FC1", 3, 1, 12, False, data), [None, 20.0, None])


class Unsupported(unittest.TestCase):
    def test_unknown_encodings_are_never_guessed(self):
        for encoding in ("mono16", "16UC1", "rgb8", "bgr8", "", "8UC1"):
            with self.assertRaises(decode.UnsupportedEncoding) as raised:
                decode.decode_image(encoding, 2, 2, 4, False, b"\x00" * 64)
            self.assertEqual(raised.exception.encoding, encoding)
            self.assertEqual(str(raised.exception), f"unsupported format {encoding}")

    def test_picture_encodings(self):
        self.assertTrue(decode.is_picture("rgb8"))
        self.assertTrue(decode.is_picture("bgr8"))
        self.assertFalse(decode.is_picture("16SC1"))
        self.assertFalse(decode.is_picture("mono16"))


class Malformed(unittest.TestCase):
    def test_short_data(self):
        with self.assertRaises(decode.MalformedFrame):
            decode.decode_image("16SC1", 32, 24, 64, False, b"\x00" * 100)

    def test_step_smaller_than_a_row(self):
        with self.assertRaises(decode.MalformedFrame):
            decode.decode_image("16SC1", 4, 1, 4, False, b"\x00" * 8)

    def test_empty_image(self):
        with self.assertRaises(decode.MalformedFrame):
            decode.decode_image("16SC1", 0, 0, 0, False, b"")


class Stats(unittest.TestCase):
    def test_min_max_average_and_hottest_pixel(self):
        values = [20.0, 21.0, 22.0, 35.5, 19.0, 20.5]  # 3 wide, 2 high
        stats = decode.grid_stats(values, 3)
        self.assertEqual(stats["min"], 19.0)
        self.assertEqual(stats["max"], 35.5)
        self.assertAlmostEqual(stats["average"], sum(values) / 6)
        self.assertEqual(stats["hot"], (0, 1))

    def test_none_values_are_ignored(self):
        stats = decode.grid_stats([None, 10.0, None, 30.0], 2)
        self.assertEqual((stats["min"], stats["max"], stats["average"], stats["hot"]), (10.0, 30.0, 20.0, (1, 1)))

    def test_no_finite_value_gives_no_stats(self):
        self.assertIsNone(decode.grid_stats([None, None], 2))


if __name__ == "__main__":
    unittest.main()
