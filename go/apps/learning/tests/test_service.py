import base64
import copy
import tempfile
import unittest

from wendy_learning.contracts import Task, canonical, digest, parse_json
from wendy_learning.service import LearningService
from wendy_learning.store import Conflict, Store
from helpers import MemoryRecorder, dataset, gate


class ServiceTests(unittest.TestCase):
    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.store = Store(self.directory.name)
        self.recorder = MemoryRecorder()
        self.service = LearningService(self.store, self.recorder)

    def tearDown(self):
        self.store.close()
        self.directory.cleanup()

    def prepare(self):
        data = dataset()
        sha = self.service.import_dataset(data.document)
        state = self.service.bind(data.task.document(), 0)
        candidate = self.service.train(sha, {"epochs": 50})
        return data, state, candidate

    def test_train_activate_predict_and_reload(self):
        data, state, candidate = self.prepare()
        activated = self.service.activate(candidate, state["revision"], gate())
        self.assertEqual(activated["status"], "active")
        example = data.document["examples"][-1]
        input_ = parse_json(self.store.read_record(example["input"]))
        result = self.service.predict(data.task.id, input_, example["input"])
        self.assertEqual(result["prediction"]["value"], "closed")
        self.assertEqual(result["prediction"]["acquisition"], input_["acquisition"])
        self.assertEqual(self.recorder.records[-1][0]["stream"], "predictions")
        self.assertIn("uncertainty", self.recorder.records[-1][2])
        self.store.close()
        self.store = Store(self.directory.name)
        self.service = LearningService(self.store, self.recorder)
        self.assertEqual(self.service.predict(data.task.id, input_, example["input"])["prediction"]["value"], "closed")

    def test_changed_camera_deactivates_and_old_model_cannot_reactivate(self):
        data, state, candidate = self.prepare()
        active = self.service.activate(candidate, state["revision"], gate())
        revised = data.task.document()
        revised["scope"]["camera"] = "moved-camera"
        new = self.service.bind(revised, active["revision"])
        self.assertIsNone(new["active"])
        self.assertEqual(new["status"], "context_changed")
        with self.assertRaises(Conflict):
            self.service.activate(candidate, new["revision"], gate())

    def test_recording_failure_prevents_activation(self):
        data, state, candidate = self.prepare()
        self.recorder.fail = True
        with self.assertRaises(OSError):
            self.service.activate(candidate, state["revision"], gate())
        self.assertIsNone(self.store.slot(data.task.id)["active"])

    def test_remote_report_does_not_authorize_bad_model(self):
        data, state, candidate = self.prepare()
        imported = self.store.get("candidate", candidate)
        last = imported["model"]["layers"][-1]
        last["weight"] = [[-x for x in row] for row in last["weight"]]
        last["bias"] = [-x for x in last["bias"]]
        imported["model_sha256"] = digest(imported["model"])
        # Leave the original perfect report untouched to exercise independent replay.
        changed = self.service.import_candidate(imported)
        with self.assertRaisesRegex(ValueError, "failed activation"):
            self.service.activate(changed, state["revision"], gate())
        self.assertIsNone(self.store.slot(data.task.id)["active"])

    def test_changed_input_cannot_reuse_old_evidence(self):
        data, state, candidate = self.prepare()
        self.service.activate(candidate, state["revision"], gate())
        example = data.document["examples"][-1]
        input_ = parse_json(self.store.read_record(example["input"]))
        input_["values"][0] += 1.
        with self.assertRaisesRegex(ValueError, "retained record"):
            self.service.predict(data.task.id, input_, example["input"])

    def test_record_import_conflict_is_atomic(self):
        data = dataset()
        item = data.document["records"][0]
        self.store.put_records([(item["reference"], base64.b64decode(item["payload_base64"]))])
        extra = data.document["records"][1]
        ref = dict(item["reference"], sha256=digest({"changed": True}))
        with self.assertRaises(Conflict):
            self.store.put_records([(extra["reference"], base64.b64decode(extra["payload_base64"])),
                                    (ref, canonical({"changed": True}))])
        self.assertEqual(self.store.inventory()["records"], 1)


if __name__ == "__main__":
    unittest.main()
