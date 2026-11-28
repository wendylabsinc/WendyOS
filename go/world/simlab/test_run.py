import json
import os
from pathlib import Path
import tempfile
import sys
import unittest
from unittest.mock import patch

import run


class CapabilityTests(unittest.TestCase):
    def setUp(self):
        self.row = {"id": "sample", "package": "./go/example", "tests": ["TestBehavior"]}
        self.package = "github.com/wendylabsinc/wendy/go/example"

    def event(self, action, test=None):
        value = {"Action": action, "Package": self.package}
        if test:
            value["Test"] = test
        return value

    def assess(self, events, code=0, repeat=1):
        return run.assess(self.row, events, code, repeat)["status"]

    def test_empty_success_is_not_capability_evidence(self):
        self.assertEqual(self.assess([self.event("pass")]), "failed")
        self.assertEqual(self.assess([]), "failed")

    def test_every_repetition_and_package_completion_required(self):
        events = [self.event("pass", "TestBehavior"), self.event("pass")]
        self.assertEqual(self.assess(events), "passed")
        self.assertEqual(self.assess(events, repeat=2), "failed")
        self.assertEqual(self.assess(events + [self.event("pass", "TestBehavior")], repeat=2), "passed")
        self.assertEqual(self.assess(events, code=1), "failed")
        self.assertEqual(self.assess(events[:-1]), "failed")

    def test_skipped_subtest_and_unrelated_pass_never_count(self):
        events = [self.event("skip", "TestBehavior/missing-firmware"),
                  self.event("pass", "TestBehavior"), self.event("pass")]
        self.assertEqual(self.assess(events), "failed")
        self.assertEqual(self.assess([self.event("pass", "TestBehaviorExtended"), self.event("pass")]), "failed")
        for event in events:
            event["Package"] = "another/package"
        self.assertEqual(self.assess(events), "failed")

    def test_catalog_selection_is_explicit_and_nonempty(self):
        rows = run.catalog()
        self.assertEqual({r["tier"] for r in run.select(rows)}, {"fast"})
        selected = run.select(rows, ["world.camera-calibration"])
        self.assertEqual([r["id"] for r in selected], ["world.camera-calibration"])
        for kwargs in ({"ids": ["typo"]}, {"device": "missing"},
                       {"ids": ["go2.motion-authority"], "device": "ip-camera"}):
            with self.assertRaises(ValueError):
                run.select(rows, **kwargs)

    def test_build_failure_is_reported_and_remaining_contracts_not_run(self):
        row = dict(self.row, build_sensorlink_sim=True)
        with tempfile.TemporaryDirectory() as directory, patch.object(run, "git", return_value="fixture"), \
                patch.object(run, "execute", return_value={"exit_code": 1}):
            report = run.run([row], [row], Path(directory))
            self.assertFalse(report["passed"])
            self.assertEqual(report["capabilities"][0]["status"], "not_run")
            self.assertIn("build failed", report["error"])
            self.assertEqual(json.loads((Path(directory)/"report.json").read_text()), report)

    def test_process_deadline_reaps_the_owned_process(self):
        with tempfile.TemporaryDirectory() as directory:
            log = Path(directory) / "process.log"
            result = run.execute([sys.executable, "-c",
                                  "import os,time; print(os.getpid(), flush=True); time.sleep(30)"],
                                 log, dict(os.environ), .3)
            self.assertIsNone(result["exit_code"])
            self.assertIn("deadline", result["error"])
            with self.assertRaises(ProcessLookupError):
                os.kill(int(log.read_text().strip()), 0)


if __name__ == "__main__":
    unittest.main()
