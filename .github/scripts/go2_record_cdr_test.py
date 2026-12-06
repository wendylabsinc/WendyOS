#!/usr/bin/env python3
"""Unit checks for the Python ROS 2 recorder's raw-sample boundary."""

import importlib.util
from pathlib import Path
import struct
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[2]
RECORDER = ROOT / ".github/regression-coverage/manual/go2-record-cdr.py"
SPEC = importlib.util.spec_from_file_location("go2_record_cdr", RECORDER)
recorder = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(recorder)


class Go2RawCDRSamples(unittest.TestCase):
    @staticmethod
    def payload(timestamp=100):
        unit = b"\x00\x00\x00\x01\x65" + b"x" * 11
        return b"\x00\x01\x00\x01" + struct.pack("<QII", timestamp, 360, len(unit)) + unit

    def test_records_exact_cdr_bytes_and_receipt_provenance(self):
        with tempfile.TemporaryDirectory() as temporary:
            output = Path(temporary)
            rows = []
            payload = self.payload()
            recorder.append_sample(output, payload, rows, 123456)
            self.assertEqual((output / "0000.cdr").read_bytes(), payload)
            self.assertEqual(rows[0]["received_monotonic_ns"], 123456)
            self.assertEqual(rows[0]["firmware_timestamp"], 100)
            self.assertEqual(rows[0]["resolution"], 360)
            self.assertEqual(rows[0]["h264_bytes"], 16)
            self.assertEqual(len(rows[0]["sha256"]), 64)

    def test_invalid_or_over_limit_samples_never_write(self):
        with tempfile.TemporaryDirectory() as temporary:
            output = Path(temporary)
            valid = self.payload()
            wrong_resolution = valid[:12] + struct.pack("<I", 720) + valid[16:]
            invalid = [
                b"",
                b"x" * (1024 * 1024 + 1),
                wrong_resolution,
                valid + b"padding-too-long",
            ]
            for payload in invalid:
                with self.subTest(length=len(payload)):
                    with self.assertRaises(ValueError):
                        recorder.append_sample(output, payload, [], 1)
            with self.assertRaises(ValueError):
                recorder.append_sample(output, valid, [{"bytes": 1}] * 1800, 1)
            with self.assertRaises(ValueError):
                recorder.append_sample(output, valid, [{"bytes": 64 * 1024 * 1024}], 1)
            self.assertEqual(list(output.iterdir()), [])


if __name__ == "__main__":
    unittest.main()
