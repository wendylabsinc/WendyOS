"""Exercise the coordinator against fake HTTP worlds without robot motion."""

import json
import tempfile
import threading
import unittest
from contextlib import contextmanager
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from unittest.mock import Mock

from reliability_batch import Cancelled, OwnedRequests, assignments, run, validate_urls
from reliability_matrix import expand


class OwnershipTests(unittest.TestCase):
    def test_stop_never_targets_a_replacement_episode(self):
        request = Mock(
            side_effect=[{"id": "ours"}, {"busy": True, "last": {"id": "other"}}]
        )
        owned = OwnedRequests(request, threading.Event())
        owned("/tasks/run", {})
        owned.stop()
        self.assertEqual(
            [call.args[0] for call in request.call_args_list],
            ["/tasks/run", "/api/twin"],
        )

    def test_stop_checks_the_current_episode_before_sending(self):
        request = Mock(
            side_effect=[
                {"id": "ours"},
                {"busy": True, "last": {"id": "ours"}},
                {"stopped": True},
            ]
        )
        owned = OwnedRequests(request, threading.Event())
        owned("/tasks/run", {})
        owned("/tasks/stop", {"archive": "ignored"})
        request.assert_called_with("/tasks/stop", {"episode_id": "ours"})

    def test_cancellation_prevents_any_new_start(self):
        cancel = threading.Event()
        cancel.set()
        request = Mock()
        with self.assertRaises(Cancelled):
            OwnedRequests(request, cancel)("/tasks/run", {})
        request.assert_not_called()

    def test_cancel_during_start_stops_the_accepted_episode(self):
        cancel = threading.Event()

        def request(path, data=None):
            if path == "/tasks/run":
                cancel.set()
                return {"id": "ours"}
            if path == "/api/twin":
                return {"busy": True, "last": {"id": "ours"}}
            return {"stopped": True}

        raw = Mock(side_effect=request)
        with self.assertRaises(Cancelled):
            OwnedRequests(raw, cancel)("/tasks/run", {})
        raw.assert_called_with("/tasks/stop", {"episode_id": "ours"})

    def test_worker_urls_must_be_independent_loopback_endpoints(self):
        for urls in (
            ["https://127.0.0.1:8894"],
            ["http://192.168.1.1:8894"],
            ["http://127.0.0.1:8894", "http://localhost:8894"],
            [],
        ):
            with self.subTest(urls=urls), self.assertRaises(ValueError):
                validate_urls(urls)

    def test_g1_matrix_is_partitioned_once_with_original_ids(self):
        path = Path(__file__).with_name("reliability-matrix.json")
        cases = [c for c in expand(json.loads(path.read_text())) if c["robot"] == "g1"]
        parts = assignments(cases, 4)
        self.assertGreater(len(cases), 0)
        self.assertEqual(sum(len(part) for part in parts), len(cases))
        self.assertLessEqual(max(map(len, parts)) - min(map(len, parts)), 1)
        self.assertEqual(
            len({case["case_id"] for part in parts for case in part}), len(cases)
        )
        for i, part in enumerate(parts):
            self.assertEqual(part, cases[i::4])


@contextmanager
def fake_world(stop_first=False):
    world = {"busy": False, "last": None, "runs": [], "stops": []}

    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *args):
            pass

        def reply(self, value):
            data = json.dumps(value).encode()
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)

        def do_GET(self):
            if self.path == "/api/status":
                return self.reply({"simulation": True, "healthy": True, "ready": True})
            self.reply(
                {
                    "robot": "g1",
                    "busy": world["busy"],
                    "recording": False,
                    "capabilities": {"reliability_environment": 1},
                    "room": {"archive": "fixture", "revision": "abc"},
                    "last": world["last"],
                }
            )

        def do_POST(self):
            data = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
            if self.path == "/tasks/stop":
                world["stops"].append(data)
                world["busy"] = False
                return self.reply({"stopped": True})
            world["runs"].append(data)
            passed = data["seed"] % 2 == 0
            status = "stopped" if stop_first else "passed" if passed else "failed"
            world["last"] = {
                "id": f"{self.server.server_port}-{len(world['runs'])}",
                "status": status,
                "success": passed and not stop_first,
                "confident": passed and not stop_first,
                "localization_passed": passed and not stop_first,
                "seed": data["seed"],
                "total_wall_s": 0.1,
            }
            self.reply(world["last"])

    server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        yield f"http://127.0.0.1:{server.server_port}", world
    finally:
        server.shutdown()
        server.server_close()
        thread.join(timeout=2)


class CoordinatorTests(unittest.TestCase):
    def test_spawned_workers_preserve_each_explicit_pose_and_failure(self):
        with tempfile.TemporaryDirectory() as temporary, fake_world() as (url, world):
            root = Path(temporary)
            path = self.matrix(root)
            spec = json.loads(path.read_text())
            suite = spec["suites"][0]
            suite["seeds"] = [0, 1]
            suite["axes"] = {"backend": ["native"], "strategy": ["explore"],
                             "pose": [{"cell": [0, 0], "heading_deg": 75},
                                      {"cell": [1, 4], "heading_deg": -110}]}
            path.write_text(json.dumps(spec))
            self.assertEqual(run(path, root / "results", [url], 20), 1)
            self.assertEqual([(r["cell"], r["heading_deg"], r["seed"]) for r in world["runs"]],
                             [([0, 0], 75, 0), ([0, 0], 75, 1), ([1, 4], -110, 0), ([1, 4], -110, 1)])
            self.assertTrue(all(r["placement"] == "manual" and "pose" not in r for r in world["runs"]))
            report = json.loads((root / "results/result.json").read_text())
            self.assertEqual(report["outcomes"], {"passed": 2, "failed": 2})
            rows = [json.loads(line) for line in (root / "results/combined-results.jsonl").read_text().splitlines()]
            self.assertEqual([row["case"] for row in rows], expand(spec))

    def matrix(self, root):
        path = root / "matrix.json"
        path.write_text(
            json.dumps(
                {
                    "version": 1,
                    "suites": [
                        {
                            "name": "test",
                            "command": "localize",
                            "robot": "g1",
                            "seeds": [0, 1, 2, 3],
                            "axes": {"backend": ["native"], "strategy": ["stationary"]},
                        }
                    ],
                }
            )
        )
        return path

    def test_two_spawned_workers_finish_and_preserve_benchmark_failures(self):
        with (
            tempfile.TemporaryDirectory() as temporary,
            fake_world() as (a, first),
            fake_world() as (b, second),
        ):
            root = Path(temporary)
            output = root / "results"
            self.assertEqual(run(self.matrix(root), output, [a, b], 20), 1)
            report = json.loads((output / "result.json").read_text())
            self.assertTrue(report["complete"])
            self.assertFalse(report["all_passed"])
            self.assertEqual(report["completed"], 4)
            self.assertEqual(report["outcomes"], {"passed": 2, "failed": 2})
            self.assertEqual(report["missing_case_ids"], [])
            self.assertEqual([x["seed"] for x in first["runs"]], [0, 2])
            self.assertEqual([x["seed"] for x in second["runs"]], [1, 3])
            self.assertTrue(
                all(x["placement"] == "random" for x in first["runs"] + second["runs"])
            )
            self.assertEqual(
                len((output / "combined-results.jsonl").read_text().splitlines()), 4
            )

    def test_operator_stop_aborts_the_batch_without_retrying(self):
        with (
            tempfile.TemporaryDirectory() as temporary,
            fake_world(stop_first=True) as (url, world),
        ):
            root = Path(temporary)
            output = root / "results"
            self.assertEqual(run(self.matrix(root), output, [url], 20), 130)
            report = json.loads((output / "result.json").read_text())
            self.assertFalse(report["complete"])
            self.assertEqual(report["outcomes"], {"stopped": 1})
            self.assertEqual(len(world["runs"]), 1)
            self.assertEqual(len(report["missing_case_ids"]), 3)

    def test_existing_output_directory_is_preserved(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            with self.assertRaises(FileExistsError):
                run(self.matrix(root), root, ["http://127.0.0.1:8894"], 20)


if __name__ == "__main__":
    unittest.main()
