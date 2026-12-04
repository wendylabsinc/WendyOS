"""Exact cleanup selections for the remaining resource observer."""
from pathlib import Path
import sys
import unittest
from unittest.mock import MagicMock, patch

sys.path.insert(0, str(Path(__file__).resolve().parent))
import hook_resources


class ComposeResourceControls(unittest.TestCase):
    def test_cleanup_selects_only_owned_ids_and_registry_refs(self):
        app = "e2e-11111111-2222-3333-4444-555555555555"
        for cleanup in (False, True):
            checks = MagicMock()
            with patch.object(hook_resources, "verify_docker_socket"), \
                 patch.object(hook_resources, "ResourceChecks", return_value=checks), \
                 patch.object(hook_resources.subprocess, "check_output", return_value=""):
                hook_resources.check(app, [10001, 10002], cleanup, ("greeter", "reporter"))
            for cmd, owns, _ in [call.args for call in checks.group.call_args_list]:
                if "images" in cmd or "image" in cmd:
                    for role in ("greeter", "reporter"):
                        tag = app + "-" + role + ":latest"
                        self.assertTrue(owns("localhost:5000/" + tag))
                        self.assertFalse(owns("registry.example/" + tag))
                        self.assertFalse(owns(tag + "-peer"))
                if "tasks" in cmd or "containers" in cmd:
                    self.assertTrue(owns(app + "_greeter"))
                    self.assertTrue(owns(app + "_reporter"))
                    self.assertFalse(owns(app + "_web"))
                    self.assertFalse(owns("peer_greeter"))

if __name__ == "__main__":
    unittest.main()
