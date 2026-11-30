"""Offline controls for the Compose argument fixture. No Docker or Agent is contacted."""
import copy
import json
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import MagicMock, patch

sys.path.insert(0, str(Path(__file__).resolve().parent))
import compose_build_args as fixture
import hook_resources


def records(values, generation):
    return {role: dict(pid=generation * 10 + index, startTicks=generation,
                       instance=f"{role}-{generation}", image=f"image-{role}-{generation}",
                       version=f"{role}:{value}", releaseHex=value.encode().hex())
            for index, (role, value) in enumerate(values.items())}


class ComposeArgumentControls(unittest.TestCase):
    def setUp(self):
        self.defaults = {"greeter": "welcome", "reporter": "report"}
        self.final = dict.fromkeys(self.defaults, "rc 2,a=b")
        self.first = records(self.defaults, 1)
        self.second = records(self.final, 2)

    def test_rejects_wrong_running_bytes_even_with_correct_http(self):
        for wrong in ("discard", "rc", "rc 2", "rc 2,a", "rc 2,a=b\n"):
            with self.subTest(wrong=wrong):
                bad = copy.deepcopy(self.second)
                bad["reporter"]["releaseHex"] = wrong.encode().hex()
                with self.assertRaisesRegex(ValueError, "reporter: baked bytes"):
                    fixture.verify_phase(bad, self.final)

    def test_rejects_wrong_http_and_missing_or_cross_wired_services(self):
        bad = copy.deepcopy(self.first)
        bad["greeter"]["version"] = bad["reporter"]["version"]
        with self.assertRaisesRegex(ValueError, "greeter: baked bytes"):
            fixture.verify_phase(bad, self.defaults)
        with self.assertRaisesRegex(ValueError, "membership"):
            fixture.verify_phase({"greeter": self.first["greeter"]}, self.defaults)
        for field in ("image", "pid", "instance"):
            with self.subTest(field=field):
                bad = copy.deepcopy(self.second)
                bad["greeter"][field] = bad["reporter"][field]
                with self.assertRaisesRegex(ValueError, "services share"):
                    fixture.verify_phase(bad, self.final)

    def test_each_service_must_replace_image_task_and_process(self):
        for role in self.defaults:
            for fields in (("image",), ("pid", "startTicks"), ("instance",)):
                with self.subTest(role=role, fields=fields):
                    bad = copy.deepcopy(self.second)
                    for field in fields:
                        bad[role][field] = self.first[role][field]
                    with self.assertRaisesRegex(ValueError, "unchanged"):
                        fixture.verify_redeployment(self.first, bad)

    def test_requires_the_exact_task_image_and_service_labels(self):
        # Exercise the actual ctr-output decoder without contacting a daemon.
        app = "fixture"
        ref = "localhost:5000/fixture-greeter:latest"
        valid = {"ID": "fixture_greeter", "Image": ref,
                 "Labels": {"sh.wendy/app.id": app, "sh.wendy/service": "greeter"}}
        image_rows = "REF TYPE DIGEST SIZE PLATFORMS LABELS\n" + ref + " manifest sha256:" + "a" * 64
        for key, value in [("ID", "foreign_greeter"), ("Image", "other.registry/fixture-greeter:latest"),
                           ("Labels", {"sh.wendy/app.id": app, "sh.wendy/service": "reporter"})]:
            with self.subTest(key=key), patch.object(fixture, "task_ids", return_value={}), \
                 patch.object(fixture, "output", side_effect=[image_rows, json.dumps(dict(valid, **{key: value}))]):
                with self.assertRaisesRegex(ValueError, "does not use its own image"):
                    fixture.observe(Path(app), {"greeter": 1234})
        for rows in (image_rows.replace(ref, "foreign/" + ref), image_rows.replace("sha256:", "broken:"),
                     image_rows + "\n" + image_rows.splitlines()[1]):
            with self.subTest(rows=rows), patch.object(fixture, "task_ids", return_value={}), \
                 patch.object(fixture, "output", side_effect=[rows, json.dumps(valid)]):
                with self.assertRaisesRegex(ValueError, ref):
                    fixture.observe(Path(app), {"greeter": 1234})

    def test_cleanup_selects_only_owned_ids_and_registry_refs(self):
        app = "e2e-11111111-2222-3333-4444-555555555555"
        for cleanup in (False, True):
            checks = MagicMock()
            with patch.object(hook_resources, "verify_private_docker"), \
                 patch.object(hook_resources, "ResourceChecks", return_value=checks), \
                 patch.object(hook_resources.subprocess, "check_output", return_value=""):
                hook_resources.check(app, [10001, 10002], cleanup, fixture.SERVICES)
            for cmd, owns, _ in [call.args for call in checks.group.call_args_list]:
                if "images" in cmd or "image" in cmd:
                    for role in fixture.SERVICES:
                        tag = app + "-" + role + ":latest"
                        self.assertTrue(owns("localhost:5000/" + tag))
                        self.assertFalse(owns("registry.example/" + tag))
                        self.assertFalse(owns(tag + "-peer"))
                if "tasks" in cmd or "containers" in cmd:
                    self.assertTrue(owns(app + "_greeter"))
                    self.assertTrue(owns(app + "_reporter"))
                    self.assertFalse(owns(app + "_web"))
                    self.assertFalse(owns("peer_greeter"))

    def drive(self, mutation=None):
        # Execute a harmless argv recorder through the real subprocess boundary.
        # Only the Linux observations are supplied here.
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            argv = root / "argv"
            recorder = root / "record.py"
            recorder.write_text(
                "import json,sys\nfrom pathlib import Path\n"
                "with Path(sys.argv[1]).open('a') as f: print(json.dumps(sys.argv[2:]), file=f)\n")
            polls = 0

            def observe(project, ports):
                nonlocal polls
                polls += 1
                services = json.loads((project / "compose.yml").read_text())["services"]
                self.assertEqual({s: cfg["build"]["args"]["RELEASE"] for s, cfg in services.items()},
                                 self.defaults)
                if polls == 2 and mutation == "source":
                    (project / "greeter/greeter.py").write_text("different")
                return self.first if polls == 1 else self.second

            same = {"instance": "peer", "pid": 101, "startTicks": 102, "version": "1.0.0"}
            after = dict(same, pid=303) if mutation == "peer" else same
            with patch.object(fixture, "observe", side_effect=observe), \
                 patch.object(fixture, "sentinel", side_effect=[same, same, after]):
                fixture.run("fixture", {"greeter": 10001, "reporter": 10002}, "peer", 10003, "pinned-image",
                            [sys.executable, str(recorder), str(argv), "run"])
            before, updated = [json.loads(line) for line in argv.read_text().splitlines()]
            self.assertEqual(before[:2], ["run", "--prefix"])
            self.assertEqual(updated, before + ["--build-arg", "RELEASE=discard", "--build-arg", "RELEASE=rc 2,a=b"])
            self.assertFalse(Path(before[2]).exists())

    def test_two_deployments_differ_only_in_build_arguments(self):
        self.drive()

    def test_rejects_modified_inputs(self):
        with self.assertRaisesRegex(ValueError, "project inputs changed"):
            self.drive("source")

    def test_rejects_replaced_sentinel(self):
        with self.assertRaisesRegex(ValueError, "unrelated HTTP task changed"):
            self.drive("peer")


if __name__ == "__main__":
    unittest.main()
