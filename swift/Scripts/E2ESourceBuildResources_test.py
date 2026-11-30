import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import call, patch

from E2ESourceBuildResources import check_resources


class SourceBuildCleanupTests(unittest.TestCase):
    app = "e2e-src-review-owned"
    peer = app + "-peer"
    builder = app + "-oci"
    agent_tag = "local.registry/" + app + ":latest"
    peer_tag = "local.registry/" + peer + ":latest"
    local_tag = peer + ":latest"

    def setUp(self):
        home = tempfile.TemporaryDirectory()
        self.addCleanup(home.cleanup)
        self.enter_patch(patch.dict(os.environ, HOME=home.name))
        self.cache = Path(home.name) / ("cache-" + self.app)
        self.cache.mkdir()
        self.state = {
            "buildx": [self.builder, "existing-builder"],
            "ctr": [self.agent_tag, self.peer_tag, "unrelated:latest"],
            "docker": [self.local_tag, self.app + ":previous"],
        }
        self.faults = set()
        self.reads = []
        self.removes = []
        self.enter_patch(patch("subprocess.check_output", side_effect=self.list_resources))
        self.enter_patch(patch("subprocess.run", side_effect=self.remove_resource))

    def enter_patch(self, patcher):
        patcher.start()
        self.addCleanup(patcher.stop)

    def list_resources(self, command, **kwargs):
        self.reads.append(command)
        for prefix, group in [
            (("docker", "buildx", "ls"), "buildx"),
            (("ctr", "-n", "default", "images", "ls"), "ctr"),
            (("docker", "image", "ls"), "docker"),
        ]:
            if command[:len(prefix)] == prefix:
                if group in self.faults:
                    raise subprocess.CalledProcessError(23, command)
                return "\n".join(self.state[group])
        self.assertIn(command, [
            ("ctr", "-n", "default", "containers", "ls", "-q"),
            ("docker", "ps", "-a", "--format", "{{.Names}}"),
            ("docker", "volume", "ls", "-q"),
        ])
        return ""

    def remove_resource(self, command, *, check):
        self.assertTrue(check)
        group = {("docker", "buildx", "rm"): "buildx", ("docker", "image", "rm"): "docker",
                 ("ctr", "-n", "default", "images", "rm"): "ctr"}[tuple(command[:-1])]
        name = command[-1]
        self.removes.append(name)
        if name in self.faults:
            raise subprocess.CalledProcessError(24, command)
        self.state[group].remove(name)

    def check(self, cleanup=True):
        check_resources(self.app, self.peer, cleanup=cleanup, ports=())

    def assert_images_clean(self):
        self.assertEqual(self.state["ctr"], ["unrelated:latest"])
        self.assertEqual(self.state["docker"], [self.app + ":previous"])

    def test_single_app_cleanup_leaves_peer_resources(self):
        check_resources(self.app, None, cleanup=True, ports=())
        self.assertIn(self.peer_tag, self.state["ctr"])
        self.assertIn(self.local_tag, self.state["docker"])
        self.assertNotIn(self.agent_tag, self.state["ctr"])
        self.assertNotIn(self.peer_tag, self.removes)
        self.assertNotIn(self.local_tag, self.removes)

    def test_healthy_cleanup_preserves_foreign_resources(self):
        self.check()
        self.assert_images_clean()
        self.assertEqual(self.state["buildx"], ["existing-builder"])
        self.assertFalse(self.cache.exists())

    def test_builder_listing_failure_still_removes_images(self):
        self.faults.add("buildx")
        with self.assertRaisesRegex(RuntimeError, "list with docker buildx ls"):
            self.check()
        self.assert_images_clean()
        self.assertNotIn(self.builder, self.removes)

    def test_builder_removal_failure_still_removes_images(self):
        self.faults.add(self.builder)
        with self.assertRaisesRegex(RuntimeError, "remove .* with docker buildx rm"):
            self.check()
        self.assert_images_clean()
        self.assertIn(self.builder, self.removes)

    def test_multiple_failures_preserve_every_diagnostic_and_continue_within_group(self):
        self.faults.update(["docker", self.agent_tag])
        with patch("shutil.rmtree", side_effect=OSError("cache locked")):
            with self.assertRaises(RuntimeError) as result:
                self.check()
        for diagnostic in ["cache locked", "list with docker image ls", "remove " + self.agent_tag]:
            self.assertIn(diagnostic, str(result.exception))
        self.assertEqual(self.state["buildx"], ["existing-builder"])
        self.assertEqual(self.state["ctr"], [self.agent_tag, "unrelated:latest"])
        self.assertEqual(self.reads[-1], ("docker", "volume", "ls", "-q"))

    def test_successful_removal_with_surviving_tag_fails_verification(self):
        with patch("subprocess.run") as remove:
            with self.assertRaises(RuntimeError) as result:
                self.check()
        self.assertIn(self.peer_tag, str(result.exception))
        self.assertIn(self.builder, str(result.exception))
        self.assertEqual(remove.call_count, 4)

    def test_both_ports_are_checked_after_inventory_and_port_errors(self):
        self.faults.add("ctr")
        with patch("socket.socket") as socket:
            bind = socket.return_value.__enter__.return_value.bind
            bind.side_effect = [OSError("busy"), None]
            with self.assertRaises(RuntimeError) as result:
                check_resources(self.app, self.peer, cleanup=True, ports=(28000, 30000))
        self.assertIn("port 28000: busy", str(result.exception))
        self.assertIn("list with ctr", str(result.exception))
        self.assertEqual(bind.call_args_list, [call(("0.0.0.0", 28000)), call(("0.0.0.0", 30000))])
        self.assertEqual(self.state["docker"], [self.app + ":previous"])

    def test_collision_preflight_never_removes_anything(self):
        with self.assertRaisesRegex(RuntimeError, "unexpected resources"):
            self.check(cleanup=False)
        self.assertEqual(self.removes, [])
        self.assertTrue(self.cache.exists())


if __name__ == "__main__":
    unittest.main()
