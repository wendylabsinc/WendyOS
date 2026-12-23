import tempfile
import threading
import unittest

from wendy_learning.demo import wait_job
from wendy_learning.http import Server
from wendy_learning.network import Client
from wendy_learning.service import LearningService, check_gate
from wendy_learning.store import Store
from helpers import MemoryRecorder, dataset, gate


class HTTPTests(unittest.TestCase):
    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.store = Store(self.directory.name)
        self.recorder = MemoryRecorder()
        self.recorder.device = "test-device"
        self.service = LearningService(self.store, self.recorder)
        self.server = Server(("127.0.0.1", 0), self.service, "owner-" * 8, "peer-" * 8)
        self.thread = threading.Thread(target=self.server.serve_forever)
        self.thread.start()
        self.url = f"http://127.0.0.1:{self.server.server_port}"
        self.owner = Client(self.url, "owner-" * 8)
        self.peer = Client(self.url, "peer-" * 8)

    def tearDown(self):
        self.server.shutdown()
        self.thread.join()
        self.server.server_close()
        self.store.close()
        self.directory.cleanup()

    def test_peer_can_train_but_cannot_read_datasets_or_activate(self):
        data = dataset()
        sha = self.peer.request("/v1/datasets/import", data.document)["sha256"]
        request = {"id": "training-1", "dataset_sha256": sha, "options": {"epochs": 50}}
        job = self.peer.request("/v1/jobs", request)
        candidate_sha = wait_job(self.peer, job)
        self.assertEqual(self.peer.request("/v1/jobs", request)["candidate_sha256"], candidate_sha)
        self.assertEqual(self.peer.artifact("candidate", candidate_sha)["schema"], "wendy.learning.v1.candidate")
        for path, body in (("/v1/state", None), ("/v1/artifacts/dataset/" + sha, None), ("/v1/activate", {})):
            with self.assertRaisesRegex(ValueError, "HTTP 403"):
                self.peer.request(path, body)
        with self.assertRaisesRegex(ValueError, "HTTP 409"):
            self.peer.request("/v1/jobs", {**request, "options": {"epochs": 51}})
        with self.assertRaisesRegex(ValueError, "HTTP 403"):
            Client(self.url, "wrong-" * 8).request("/healthz")
        for path, body in (("/v1/learn", {"id": "no", "intent": "learn a drawer"}), ("/v1/sources", None)):
            with self.assertRaisesRegex(ValueError, "HTTP 403"):
                self.peer.request(path, body)

    def test_owner_can_request_inspect_and_pause_learning(self):
        request = {"id": "test/request", "intent": "recognize a closed drawer"}
        self.assertEqual(self.owner.request("/v1/learn", request)["request"], request)
        self.assertEqual(self.owner.request("/v1/learn/test%2Frequest")["request"], request)
        state = self.owner.request("/v1/learn/test%2Frequest/control", {"enabled": False})
        self.assertFalse(state["enabled"])
        self.assertEqual(state["status"], "paused")
        self.assertEqual(len(self.owner.request("/v1/learn")["requests"]), 1)

    def test_coverage_cannot_hide_a_missing_class(self):
        data = dataset()
        metrics = {"samples": 100, "groups": 10, "coverage": .99, "cpu_predict_p95_ms": .1,
                   "accepted_accuracy": 1., "false_positive_rate": 0., "class_coverage": {"open": 1., "closed": 0.}}
        self.assertIn("class_coverage", check_gate(data.task, metrics, gate()))


if __name__ == "__main__":
    unittest.main()
