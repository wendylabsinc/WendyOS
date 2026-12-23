import hashlib
import io
import json
from pathlib import Path
import tarfile
import tempfile
import unittest
from unittest.mock import patch

from diagnostic_export import inventory, write_archive


class DiagnosticExportTest(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        self.batch = Path(self.temporary.name).resolve() / "batch"
        (self.batch / "matrix").mkdir(parents=True)
        (self.batch / "world-0").mkdir()
        self.source = self.batch / "world-0/trace.jsonl"
        self.payload = b'{"kind":"physics","epoch":1}\n'
        self.source.write_bytes(self.payload)
        self.row = {"case": {"case_id": "case"}, "result": {
            "id": "episode", "trajectory_traces": [{
                "path": str(self.source), "bytes": len(self.payload),
                "sha256": hashlib.sha256(self.payload).hexdigest(),
            }],
        }}
        self.write_rows()
        (self.batch / "supervisor.json").write_text('{"worlds_stopped":true}')

    def tearDown(self):
        self.temporary.cleanup()

    def write_rows(self):
        (self.batch / "matrix/combined-results.jsonl").write_text(json.dumps(self.row) + "\n")

    def test_completed_export_retains_exact_bytes_and_episode_identity(self):
        manifest = inventory(self.batch)
        stream = io.BytesIO()
        write_archive(self.batch, stream, manifest)
        stream.seek(0)
        with tarfile.open(fileobj=stream, mode="r:gz") as archive:
            self.assertEqual(archive.getnames(), ["manifest.json", "world-0/trace.jsonl"])
            self.assertEqual(json.load(archive.extractfile("manifest.json")), manifest)
            self.assertEqual(archive.extractfile("world-0/trace.jsonl").read(), self.payload)
        self.assertEqual(manifest["files"][0]["episode_id"], "episode")
        self.assertEqual(manifest["files"][0]["case_id"], "case")

    def test_running_world_or_changed_artifact_is_refused(self):
        (self.batch / "supervisor.json").write_text('{"worlds_stopped":false}')
        with self.assertRaisesRegex(ValueError, "worlds stop"):
            inventory(self.batch)
        (self.batch / "supervisor.json").write_text('{"worlds_stopped":true}')
        self.source.write_bytes(self.payload.replace(b"1", b"2"))
        with self.assertRaisesRegex(ValueError, "digest differs"):
            inventory(self.batch)

    def test_other_worlds_and_symlinks_are_refused(self):
        entry = self.row["result"]["trajectory_traces"][0]
        entry["path"] = str(self.batch / "world-4/trace.jsonl")
        self.write_rows()
        with self.assertRaisesRegex(ValueError, "outside this batch"):
            inventory(self.batch)
        alias = self.batch / "world-0/alias.jsonl"
        alias.symlink_to(self.source)
        entry["path"] = str(alias)
        self.write_rows()
        with self.assertRaisesRegex(ValueError, "symlinks"):
            inventory(self.batch)

    def test_batch_and_individual_file_limits_are_still_enforced(self):
        size = len(self.payload)
        with patch("diagnostic_export.MAX_BATCH_BYTES", size):
            self.assertEqual(len(inventory(self.batch)["files"]), 1)
        with patch("diagnostic_export.MAX_BATCH_BYTES", size - 1):
            with self.assertRaisesRegex(ValueError, "export bounds"):
                inventory(self.batch)
        with patch("diagnostic_export.MAX_FILE_BYTES", size - 1):
            with self.assertRaisesRegex(ValueError, "size differs"):
                inventory(self.batch)


if __name__ == "__main__":
    unittest.main()
