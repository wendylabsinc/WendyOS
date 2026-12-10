import base64
import copy
import unittest

from wendy_learning.contracts import canonical, parse_json
from wendy_learning.dataset import Dataset, materialize
from helpers import dataset


class DatasetTests(unittest.TestCase):
    def test_roundtrip_and_materialization_retain_exact_inputs(self):
        original = dataset()
        restored = Dataset.load(canonical(original.document))
        self.assertEqual(restored.sha256, original.sha256)
        lookup = {canonical(r["reference"]): base64.b64decode(r["payload_base64"])
                  for r in original.document["records"]}
        frozen = materialize(original.task, original.document["examples"], lambda ref: lookup[canonical(ref)])
        self.assertEqual(frozen.batches["test"].ids, original.batches["test"].ids)

    def test_missing_or_corrupt_evidence_is_not_a_dataset(self):
        original = dataset()
        raw = copy.deepcopy(original.document)
        raw["records"].pop()
        with self.assertRaisesRegex(ValueError, "unavailable"):
            Dataset.load(raw)
        raw = copy.deepcopy(original.document)
        raw["records"][0]["payload_base64"] = base64.b64encode(b"changed").decode()
        with self.assertRaisesRegex(ValueError, "checksum"):
            Dataset.load(raw)

    def test_episode_leakage_and_input_reuse_are_rejected(self):
        original = dataset()
        raw = copy.deepcopy(original.document)
        raw["examples"][-1]["group"] = raw["examples"][0]["group"]
        with self.assertRaisesRegex(ValueError, "leakage"):
            Dataset.load(raw)
        raw = copy.deepcopy(original.document)
        raw["examples"][-1]["input"] = raw["examples"][0]["input"]
        with self.assertRaisesRegex(ValueError, "only once"):
            Dataset.load(raw)

    def test_simulation_cannot_be_relabeled_physical(self):
        raw = copy.deepcopy(dataset().document)
        raw["task"]["domain"] = "physical"
        with self.assertRaisesRegex(ValueError, "execution domain"):
            Dataset.load(raw)

    def test_context_is_dependency_specific(self):
        spec = dataset().task
        spec.check_context(dict(spec.scope, unrelated="new"), spec.feature_version, spec.domain)
        with self.assertRaisesRegex(ValueError, "context changed"):
            spec.check_context(dict(spec.scope, camera="moved"), spec.feature_version, spec.domain)

    def test_json_duplicate_keys_and_nonfinite_values_rejected(self):
        for raw in ('{"a":1,"a":2}', '{"value":NaN}'):
            with self.assertRaises(ValueError):
                parse_json(raw)


if __name__ == "__main__":
    unittest.main()
