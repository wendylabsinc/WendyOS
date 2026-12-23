import json
import os
import subprocess
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))

import fetcher

DEVICE = "cloud://tunnel.example:443/org/7/asset/42"
BANNER = "Connecting to thermal-hub via cloud tunnel...\n"


def listing(*episodes, in_progress=()):
    return json.dumps({"episodes": list(episodes), "in_progress": list(in_progress), "reports_in_progress": True})


def episode(episode_id, started, size=300_000, sources=("applications", "ros2:sensorlink:domain-0:/sensorlink/a/thermal")):
    # protojson writes 64-bit integers as strings.
    return {"id": episode_id, "name": "thermal-wall-alerts", "state": "complete", "started_unix_nanos": str(started),
            "size_bytes": str(size), "trigger_reason": "event:thermal_alert", "campaign_name": "thermal-wall-alerts", "sources": list(sources)}  # fmt: skip


class FakeRunner:
    """Stands in for the wendy CLI: records every command, answers the
    listing, and "downloads" by creating the destination directory."""

    def __init__(self, listing_output, fail_download=None):
        self.listing_output = listing_output
        self.fail_download = fail_download or {}
        self.calls = []

    def __call__(self, argv, timeout):
        self.calls.append((list(argv), timeout))
        if argv[3] == "episodes":
            if isinstance(self.listing_output, Exception):
                raise self.listing_output
            return self.listing_output
        episode_id = argv[4]
        if episode_id in self.fail_download:
            return 1, "", self.fail_download[episode_id]
        destination = argv[argv.index("--output") + 1]
        os.makedirs(destination)
        with open(os.path.join(destination, "manifest.json"), "w") as handle:
            handle.write("{}")
        return 0, BANNER + json.dumps({"episode": episode_id, "destination": destination, "files": ["manifest.json"], "bytes": 2}) + "\n", ""

    def downloads(self):
        return [argv[4] for argv, _ in self.calls if argv[3] == "download"]


class Commands(unittest.TestCase):
    def test_the_exact_commands(self):
        self.assertEqual(fetcher.list_command("wendy", DEVICE), ["wendy", "--json", "data", "episodes", "--device", DEVICE])
        self.assertEqual(
            fetcher.download_command("wendy", DEVICE, "20261203T005221Z-b7884a44", "/data/episodes"),
            ["wendy", "--json", "data", "download", "20261203T005221Z-b7884a44", "--output",
             "/data/episodes/20261203T005221Z-b7884a44", "--non-interactive", "--device", DEVICE],  # fmt: skip
        )

    def test_the_tunnel_banner_before_the_json_is_skipped(self):
        self.assertEqual(fetcher.parse_json_line(BANNER + '{"episodes":[]}\n'), {"episodes": []})
        self.assertEqual(fetcher.parse_json_line('\x1b[2mnote\x1b[0m\n{"a":1}'), {"a": 1})
        self.assertIsNone(fetcher.parse_json_line(BANNER))
        self.assertIsNone(fetcher.parse_json_line("{not json}\n[1,2]\n"))


class Fetching(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.directory = os.path.join(self.tmp.name, "episodes")

    def fetcher(self, runner, **options):
        return fetcher.EpisodeFetcher(DEVICE, self.directory, runner=runner, cli="wendy", **options)

    def run_once(self, fetch, level="INFO"):
        with self.assertLogs("thermalwall.fetcher", level=level):
            return fetch.run_once()

    def test_downloads_what_is_new_newest_first(self):
        os.makedirs(os.path.join(self.directory, "ep-have"))
        runner = FakeRunner((0, BANNER + listing(episode("ep-old", 100), episode("ep-have", 200), episode("ep-new", 300)), ""))
        fetch = self.fetcher(runner)
        self.assertEqual(self.run_once(fetch), ["ep-new", "ep-old"])
        self.assertEqual(runner.calls[0], (["wendy", "--json", "data", "episodes", "--device", DEVICE], fetcher.LIST_TIMEOUT_SECONDS))
        self.assertEqual(
            runner.calls[1],
            (["wendy", "--json", "data", "download", "ep-new", "--output", os.path.join(self.directory, "ep-new"),
              "--non-interactive", "--device", DEVICE], fetcher.DOWNLOAD_TIMEOUT_SECONDS),  # fmt: skip
        )
        self.assertTrue(os.path.isdir(os.path.join(self.directory, "ep-old")))
        status = fetch.status()
        self.assertTrue(status["ok"])
        self.assertEqual(status["device"], DEVICE)
        self.assertEqual(status["text"], f"In step with {DEVICE}: it lists 3 finished episodes, 2 downloaded just now.")
        self.assertIsNotNone(status["checked"])
        # The next round has nothing to do.
        self.assertEqual(fetch.run_once(), [])
        self.assertEqual(runner.downloads(), ["ep-new", "ep-old"])

    def test_leaves_out_what_is_not_for_the_wall(self):
        runner = FakeRunner((0, listing(
            episode("ep-camera", 400, sources=("applications", "camera:front")),
            episode("ep-huge", 300, size=10 * 1024**3),
            episode("../escape", 200),
            episode("ep ok?", 150),
            episode("ep-good", 100),
            in_progress=[episode("ep-recording", 500)],
        ), ""))  # fmt: skip
        fetch = self.fetcher(runner)
        self.assertEqual(self.run_once(fetch), ["ep-good"])
        self.assertIn("1 left out for being larger than 500 MB", fetch.status()["text"])
        self.assertEqual(sorted(os.listdir(self.directory)), ["ep-good"])

    def test_an_agent_that_lists_no_sources_is_still_fetched(self):
        bare = {"id": "ep-bare", "started_unix_nanos": "5"}
        runner = FakeRunner((0, json.dumps({"episodes": [bare]}), ""))
        self.assertEqual(self.run_once(self.fetcher(runner)), ["ep-bare"])

    def test_only_the_newest_few(self):
        runner = FakeRunner((0, listing(*[episode(f"ep-{n}", n) for n in range(1, 8)]), ""))
        self.assertEqual(self.run_once(self.fetcher(runner, limit=3)), ["ep-7", "ep-6", "ep-5"])

    def test_a_failed_listing_is_a_status_line_not_a_crash(self):
        runner = FakeRunner((1, "", "Connecting to thermal-hub via cloud tunnel...\n\x1b[31mError: device is offline\x1b[0m\n"))
        fetch = self.fetcher(runner)
        self.assertEqual(self.run_once(fetch, "WARNING"), [])
        status = fetch.status()
        self.assertFalse(status["ok"])
        self.assertEqual(status["text"], f"Could not list the episodes of {DEVICE}: Error: device is offline")
        self.assertFalse(os.path.exists(self.directory))

    def test_cli_trouble_in_words(self):
        cases = [
            (FileNotFoundError(2, "No such file"), "the wendy CLI was not found (tried to run 'wendy')"),
            (subprocess.TimeoutExpired("wendy", 60), "the wendy CLI did not answer within 60 s"),
            (PermissionError(13, "Permission denied"), "the wendy CLI could not be started"),
            ((0, BANNER, ""), "the wendy CLI printed no JSON"),
            ((3, "", ""), "the wendy CLI exited with status 3"),
        ]
        for output, expected in cases:
            fetch = self.fetcher(FakeRunner(output))
            self.assertEqual(self.run_once(fetch, "WARNING"), [])
            self.assertFalse(fetch.status()["ok"])
            self.assertIn(expected, fetch.status()["text"])

    def test_a_failed_download_is_reported_and_given_up_after_three_attempts(self):
        runner = FakeRunner((0, listing(episode("ep-bad", 200), episode("ep-good", 100)), ""), fail_download={"ep-bad": "Error: checksum mismatch\n"})
        fetch = self.fetcher(runner)
        self.assertEqual(self.run_once(fetch, "WARNING"), ["ep-good"])
        self.assertEqual(fetch.status()["text"], "Could not download episode ep-bad: Error: checksum mismatch")
        self.run_once(fetch, "WARNING")
        self.run_once(fetch, "WARNING")
        self.assertIn("Gave up on it after 3 attempts.", fetch.status()["text"])
        self.assertEqual(runner.downloads().count("ep-bad"), 3)
        with self.assertLogs("thermalwall.fetcher", level="INFO"):
            fetch.run_once()  # no fourth attempt, and the status is healthy again
        self.assertEqual(runner.downloads().count("ep-bad"), 3)
        self.assertTrue(fetch.status()["ok"])

    def test_the_thread_survives_a_bug_and_says_so(self):
        def broken(argv, timeout):
            raise RuntimeError("boom")

        fetch = self.fetcher(broken, interval=0.01)
        with self.assertLogs("thermalwall.fetcher", level="ERROR"):
            fetch.start()
            for _ in range(200):
                if not fetch.status()["ok"]:
                    break
                import time

                time.sleep(0.01)
            fetch.stop()
        self.assertEqual(fetch.status()["text"], "Fetching episodes failed: boom")


if __name__ == "__main__":
    unittest.main()
