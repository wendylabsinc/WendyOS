import base64
import hashlib
import tempfile
import threading
import unittest
from datetime import datetime, timezone
from unittest.mock import patch

from wendy_learning.autonomy import Autonomy
from wendy_learning.contracts import FAMILIES, SCHEMA, canonical
from wendy_learning.dataset import input_record
from wendy_learning.fixtures import TITLES, examples, extract, task
from wendy_learning.service import LearningService
from wendy_learning.sources import register
from wendy_learning.store import Store
from helpers import MemoryRecorder


class AutonomousTests(unittest.TestCase):
    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.store = Store(self.directory.name)
        self.service = LearningService(self.store, MemoryRecorder())
        self.auto = Autonomy(self.service, start=False)

    def tearDown(self):
        self.auto.close()
        self.store.close()
        self.directory.cleanup()

    def seed(self, family, labels=True):
        spec = None
        for split, i, media, target in examples(family):
            values, names, version = extract(family, media)
            if spec is None:
                spec = task(family, names, version, "autonomous")
                register(self.service, spec.document(), TITLES[family])
            acquired = {"clock": "PROCEDURAL_FIXTURE", "epoch": f"{family}-{split}-{i // 8}",
                        "time_ns": i * 1000000000, "error_ns": 0}
            inp = input_record(spec, values.tolist(), acquired)
            ref = self.service.record("inputs", inp)
            if labels:
                self.service.record("labels", {"schema": SCHEMA + ".label", "input": ref, "target": target,
                                               "method": "simulation", "verified": True, "evidence": []})
        return spec, inp, ref

    def settle(self, count=12):
        for _ in range(count):
            self.auto.tick()

    def test_six_intents_train_once_follow_new_input_and_resume(self):
        for family in FAMILIES:
            with self.subTest(family=family):
                self.auto.submit({"id": family, "intent": TITLES[family], "domain": "simulation"})
                spec, inp, _ = self.seed(family)
                self.settle()
                state = self.auto.get(family)
                self.assertEqual(state["status"], "active", state)
                self.assertEqual(state["fits"], 1)
                self.assertEqual(state["inference_mode"], "recorded")
                self.assertGreater(state["predictions"], 0)
                partitions = state["partitions"]
                inp["acquisition"]["epoch"] += "-next"
                ref = self.service.record("inputs", inp)
                self.settle()
                state = self.auto.get(family)
                self.assertEqual(state["latest"]["prediction"]["input"], ref)
                self.assertEqual(state["fits"], 1)
                self.assertEqual(state["partitions"], partitions)
                self.auto = Autonomy(self.service, start=False)
                self.settle(2)
                self.assertEqual(self.auto.get(family)["fits"], 1)

    def test_waits_for_labels_and_physical_request_excludes_fixtures(self):
        self.auto.submit({"id": "physical", "intent": "recognize a closed drawer"})
        self.auto.submit({"id": "sim", "intent": "recognize a closed drawer", "domain": "simulation"})
        spec, inp, ref = self.seed("object-state", labels=False)
        self.settle()
        self.assertEqual(self.auto.get("physical")["status"], "waiting_for_source")
        self.assertEqual(self.auto.get("sim")["status"], "waiting_for_labels")
        self.assertEqual(self.auto.get("sim")["fits"], 0)
        self.auto.feedback("sim", ref, "closed")
        self.settle(2)
        self.assertEqual(self.auto.get("sim")["labels"], 1)
        self.auto.feedback("sim", ref, "open")
        self.settle(2)
        self.assertEqual(self.auto.get("sim")["conflicting_labels"], 1)

    def test_binding_change_invalidates_and_pause_prevents_activation(self):
        self.auto.submit({"id": "drawer", "intent": "closed drawer", "domain": "simulation"})
        spec, _, _ = self.seed("object-state")
        entered, release = threading.Event(), threading.Event()
        original = self.auto.train
        def delayed(*args):
            entered.set()
            release.wait(5)
            return original(*args)
        with patch.object(self.auto, "train", delayed):
            thread = threading.Thread(target=lambda: self.settle(4))
            thread.start()
            self.assertTrue(entered.wait(5))
            self.auto.enable("drawer", False)
            release.set()
            thread.join(10)
            self.assertFalse(thread.is_alive())
        self.assertEqual(self.auto.get("drawer")["status"], "paused")
        self.assertIsNone(self.store.slot("learn/drawer")["active"])
        # A pause during fitting must permit a later resume to activate a fresh fit.
        self.auto.enable("drawer", True)
        self.settle()
        self.assertEqual(self.auto.get("drawer")["status"], "active")
        changed = spec.document()
        changed["scope"]["sensor"] = "moved-camera"
        register(self.service, changed)
        self.settle()
        self.assertIsNone(self.store.slot("learn/drawer")["active"])
        self.assertEqual(self.auto.get("drawer")["status"], "waiting_for_labels")

    def test_raw_perception_evidence_extracts_features_without_self_labels(self):
        _, _, media, _ = next(examples("object-state"))
        raw = base64.b64decode(media["jpeg_base64"])
        sha = hashlib.sha256(raw).hexdigest()
        ref = {"device": "camera-device", "app": "dev.wendy.perception", "service": "", "stream": "frames", "record_id": sha, "sha256": sha}
        obs = {"version": 1, "id": "observation-1", "source": "door-camera", "entity": "drawer", "property": "state",
               "origin": "inferred", "value": {"text": "closed"}, "at": datetime.now(timezone.utc).isoformat(),
               "epoch": "camera-1", "quality": "good", "clock_error_ms": 1., "learn_normal": True,
               "evidence": [{"source_id": "app:dev.wendy.perception/frames", "record_id": sha, "sha256": sha,
                             "retained": True, "origin": "measured"}]}
        payload = canonical(obs)
        obs_ref = {**ref, "stream": "observations", "record_id": "obs-1", "sha256": hashlib.sha256(payload).hexdigest()}
        self.store.put_records([(obs_ref, payload)])
        self.auto.tick()
        self.assertFalse(self.auto.sources())
        self.store.put_records([(ref, raw)])
        self.settle(4)
        source = self.auto.sources()[0]
        self.assertEqual(source["task"]["family"], "object-state")
        self.assertEqual(source["task"]["domain"], "physical")
        samples = self.store.source_samples(source["id"], source["signature"])
        self.assertEqual(len(samples), 1)
        self.assertIsNone(samples[0]["label"])
        # A malformed imported observation cannot block all following records.
        bad = {**obs, "epoch": None}
        self.service.record("media", bad)
        self.settle(2)
        self.assertIsNotNone(self.store.automatic_get("cursor", "rejected-record"))


if __name__ == "__main__":
    unittest.main()
