import hashlib
import io
import os
import struct
import unittest
from unittest.mock import patch

from wendy_learning.recording import Recorder, crc32c, protocol, read_export


class RecordingTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.pb = protocol()

    def export(self):
        stored = self.pb["StoredRecord"](app_id="fixture-app", service="worker", stream="inputs")
        stored.record.id = "record-1"
        stored.record.payload = b"retained input"
        raw = stored.SerializeToString()
        return struct.pack("!II", len(raw), crc32c(raw)) + raw

    def test_export_preserves_original_identity_and_checks_crc(self):
        raw = self.export()
        rows = list(read_export(io.BytesIO(raw), "device-1", self.pb))
        ref, payload, _ = rows[0]
        self.assertEqual(ref["service"], "worker")
        self.assertEqual(ref["sha256"], hashlib.sha256(payload).hexdigest())
        for broken in (raw[:-1], raw[:10] + bytes([raw[10] ^ 1]) + raw[11:]):
            with self.assertRaisesRegex(ValueError, "corrupt"):
                list(read_export(io.BytesIO(broken), "device-1", self.pb))

    def test_unknown_ack_retries_identical_envelope(self):
        packets = []
        pb = self.pb
        class Socket:
            def __enter__(self): return self
            def __exit__(self, *args): pass
            def settimeout(self, value): pass
            def connect(self, path): pass
            def send(self, raw):
                packets.append(raw)
                return len(raw)
            def recv(self, size):
                if len(packets) == 1:
                    raise TimeoutError("acknowledgement lost")
                record = pb["Record"].FromString(packets[-1])
                return pb["Ack"](id=record.id, state=2).SerializeToString()
        recorder = Recorder("/unused", "device-1")
        with patch("wendy_learning.recording.socket.socket", return_value=Socket()):
            ref, _ = recorder.record("predictions", {"state": "unknown"}, uncertainty=.9)
        self.assertEqual(packets[0], packets[1])
        self.assertEqual(pb["Record"].FromString(packets[0]).id, ref["record_id"])
        self.assertAlmostEqual(pb["Record"].FromString(packets[0]).uncertainty, .9)


if __name__ == "__main__":
    unittest.main()
