import contextlib
import io
import json
from pathlib import Path
import tempfile
import unittest

from wendy_learning.contracts import FAMILIES
from wendy_learning.demo import main, render_report
from wendy_learning.recording import protocol, read_export
from wendy_learning.verify import verify


class DemoTests(unittest.TestCase):
    def test_six_recipes_transfer_replay_and_invalidate(self):
        with tempfile.TemporaryDirectory() as root:
            output = Path(root) / "run"
            with contextlib.redirect_stdout(io.StringIO()):
                self.assertEqual(main(["--output", str(output)]), 0)
            report = json.loads((output / "report.json").read_bytes())
            self.assertEqual([row["family"] for row in report["results"]], list(FAMILIES))
            self.assertNotEqual(report["consumer"]["device"], report["trainer"]["device"])
            for row in report["results"]:
                self.assertEqual(row["status"], "passed")
                self.assertTrue(row["context_invalidated"])
                self.assertTrue(row["incompatible_model_rejected"])
                self.assertGreater(row["metrics"]["groups"], 1)
                observations = json.loads((output / row["family"] / "observations.json").read_bytes())
                self.assertTrue(all(o["origin"] == "simulated" and not o.get("learn_normal") for o in observations))
            pb = protocol()
            streams = {}
            for path in (output / "consumer" / "journal").glob("*.wdr"):
                with path.open("rb") as source:
                    records = list(read_export(source, "local-demo-consumer", pb))
                streams[path.stem] = len(records)
                self.assertTrue(all(ref["sha256"] and payload for ref, payload, _ in records))
            self.assertEqual(set(streams), {"media", "inputs", "labels", "lifecycle", "predictions"})
            self.assertEqual(streams["predictions"], 12)
            self.assertEqual(streams["labels"], 960)
            verified = verify(report, output / "consumer" / "journal", "local-demo-consumer")
            self.assertEqual(verified["matched_predictions"], 12)
            report["results"][0]["candidate_sha256"] = "0" * 64
            with self.assertRaisesRegex(ValueError, "candidate"):
                verify(report, output / "consumer" / "journal", "local-demo-consumer")

    def test_report_escapes_errors(self):
        rendered = render_report({"transport": "<script>", "results": [
            {"family": "object-state", "status": "failed", "error": "<script>alert(1)</script>"}]})
        self.assertNotIn("<script>", rendered)
        self.assertIn("&lt;script&gt;", rendered)


if __name__ == "__main__":
    unittest.main()
