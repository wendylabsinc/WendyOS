import hashlib
from pathlib import Path
import struct
import tempfile
import unittest

from wendy_learning.contracts import canonical
from wendy_learning.local import local_service
from wendy_learning.recording import crc32c, protocol
from wendy_learning.watch import Watcher


class WatchTests(unittest.TestCase):
    def test_real_wdr_framing_imports_and_deduplicates_without_reclaim(self):
        pb = protocol()
        with tempfile.TemporaryDirectory() as root, local_service(Path(root) / "service", "consumer") as client:
            path = Path(root) / "export.wdr"
            value = canonical({"version": 1, "raw": "retained sensor evidence"})
            stored = pb["StoredRecord"](app_id="camera-app", stream="frames")
            stored.record.id, stored.record.payload = hashlib.sha256(value).hexdigest(), value
            raw = stored.SerializeToString(deterministic=True)
            path.write_bytes(struct.pack("!II", len(raw), crc32c(raw)) + raw)
            watcher = Watcher(client, "device-identity")
            self.assertEqual(watcher.import_file("frames", path), 1)
            self.assertEqual(watcher.import_file("frames", path), 0)
            self.assertEqual(client.request("/v1/state")["records"], 1)
            # A fresh watcher re-imports safely using the original immutable record identity.
            self.assertEqual(Watcher(client, "device-identity").import_file("frames", path), 1)
            self.assertEqual(client.request("/v1/state")["records"], 1)
            corrupt = bytearray(path.read_bytes())
            corrupt[-1] ^= 1
            path.write_bytes(corrupt)
            with self.assertRaisesRegex(ValueError, "corrupt"):
                watcher.import_file("frames", path)
            self.assertEqual(client.request("/v1/state")["records"], 1)


if __name__ == "__main__":
    unittest.main()
