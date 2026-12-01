"""Controlled producer-boundary validation; no real CLI/Agent or LAN run."""

import contextlib
import io
from pathlib import Path
from subprocess import CompletedProcess, TimeoutExpired
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import agent_journey as journey


class IssueBoundaryTests(unittest.TestCase):
    seed = "The device will start Closed; its owner is this computer's local key sha256:fixture.\n"

    def desktop_result(self, model, known):
        if known:
            return CompletedProcess([], 1, self.seed + "Fetching available devices...\n",
                                    f'✗ device type "{model}" not found in manifest; available: fixture\n')
        label = "Linux machine" if model == "linux-desktop" else "Mac"
        return CompletedProcess([], 2, "",
                                f"✗ --close is not supported for {label} installs: they write no config partition; "
                                "install without --close, then run 'wendy device access close'\n")

    def desktop(self, results, change_key=False):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            key = root / "local-operator-key.pem"
            key.write_text("inert fixture identity")
            computer = SimpleNamespace(directory=root, fingerprint="sha256:fixture", environment={})
            def execute(*args, **kwargs):
                if change_key:
                    key.write_text("changed inert fixture identity")
                result = next(results)
                if isinstance(result, Exception):
                    raise result
                return result
            output = io.StringIO()
            with patch.object(journey, "Computer", return_value=computer), \
                    patch.object(journey.subprocess, "run", side_effect=execute), \
                    contextlib.redirect_stdout(output):
                journey.desktop_close_validation(root, Path("/inert/wendy"))
            return output.getvalue().splitlines()[-1]

    def test_desktop_known_and_correct_are_distinct(self):
        for known, marker in ((True, "AUTH_MODES_DESKTOP_MANIFEST_ROUTE"),
                              (False, "DESKTOP_CLOSE_CONTRACT_PASSED")):
            self.assertEqual(self.desktop(iter(self.desktop_result(m, known)
                                              for m in ("linux-desktop", "headless-mac"))), marker)

    def test_desktop_clean_optional_owner_announcement_remains_correct(self):
        results = [self.desktop_result(m, False) for m in ("linux-desktop", "headless-mac")]
        for result in results:
            result.stdout = self.seed
        self.assertEqual(self.desktop(iter(results)), "DESKTOP_CLOSE_CONTRACT_PASSED")

    def test_desktop_mixed_routes_remain_errors_in_both_orders(self):
        for first in (False, True):
            with self.assertRaisesRegex(AssertionError, "mixed"):
                self.desktop(iter([self.desktop_result("linux-desktop", first),
                                   self.desktop_result("headless-mac", not first)]))

    def test_desktop_unrelated_stderr_and_timeouts_remain_errors(self):
        for known in (False, True):
            result = self.desktop_result("linux-desktop", known)
            result.stderr += "warning: catalog unavailable\n"
            with self.assertRaisesRegex(AssertionError, "unexpected desktop"):
                self.desktop(iter([result]))
        with self.assertRaises(TimeoutExpired):
            self.desktop(iter([TimeoutExpired("inert command", 20)]))

    def test_desktop_identity_changes_and_fetch_before_refusal_remain_errors(self):
        with self.assertRaisesRegex(AssertionError, "changed the local identity"):
            self.desktop(iter([self.desktop_result("linux-desktop", True)]), change_key=True)
        result = self.desktop_result("linux-desktop", False)
        result.stdout += "Fetching available devices...\n"
        with self.assertRaisesRegex(AssertionError, "unexpected desktop"):
            self.desktop(iter([result]))

    def test_discovery_known_and_correct_are_distinct(self):
        for glyph, legend, marker in (
            ("○", "● provisioned  ○ unprovisioned", "AUTH_MODES_WARM_DISCOVERY_LOST_CLOSED"),
            ("◐", "● provisioned  ○ unprovisioned  ◐ closed (trusted keys only)",
             "WARM_DISCOVERY_CLOSED_CONTRACT_PASSED"),
        ):
            table = f"{glyph} AuthModes-fixture 192.0.2.1\n{legend}\n"
            self.assertEqual(journey.warm_discovery_marker(table, "AuthModes-fixture", "192.0.2.1"), marker)

    def test_discovery_mixed_missing_and_unrelated_output_remain_errors(self):
        known = "○ AuthModes-fixture 192.0.2.1\n● provisioned  ○ unprovisioned\n"
        for table in (
            known + "warning: unrelated failure\n", known + "AuthModes-fixture 192.0.2.1\n",
            known.replace("○ AuthModes", "○ ◐ AuthModes"),
            known + "◐ closed (trusted keys only)\n",
            known.replace("192.0.2.1", "192.0.2.2"),
            known.replace("192.0.2.1", "192.0.2.10"),
            known.replace("AuthModes-fixture", "AuthModes-fixture-other"),
            known.replace("○ unprovisioned", "○ unprovisioned ! not using mTLS"),
        ):
            with self.subTest(table=table), self.assertRaises(AssertionError):
                journey.warm_discovery_marker(table, "AuthModes-fixture", "192.0.2.1")


if __name__ == "__main__":
    unittest.main()
