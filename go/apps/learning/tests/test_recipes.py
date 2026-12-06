import copy
import unittest

import numpy as np

from wendy_learning.contracts import canonical
from wendy_learning.recipes import Predictor, evaluate, train, train_and_evaluate
from helpers import dataset


class RecipeTests(unittest.TestCase):
    def test_each_classifier_learns_held_out_examples_and_rejects_novel_inputs(self):
        for family in ("object-state", "acoustic-state", "contact-state"):
            with self.subTest(family=family):
                data = dataset(family)
                candidate = train_and_evaluate(data, epochs=50)
                self.assertGreater(candidate["test"]["accuracy"], .95)
                self.assertGreater(candidate["test"]["coverage"], .8)
                self.assertEqual(candidate["test"]["false_positive_rate"], 0.)
                self.assertEqual(Predictor(candidate["model"]).predict([100., 100.])["status"], "unknown")

    def test_local_dynamics_recovers_known_mapping(self):
        data = dataset("local-dynamics")
        candidate = train_and_evaluate(data)
        self.assertLess(candidate["test"]["rmse"][0], .001)
        prediction = Predictor(candidate["model"]).predict([.2, -.3])
        self.assertAlmostEqual(prediction["value"][0], .43, places=3)

    def test_anomaly_model_learns_only_normal_and_keeps_detecting_persistent_change(self):
        data = dataset("normal-operation", n=64)
        candidate = train_and_evaluate(data)
        self.assertEqual(candidate["test"]["miss_rate"], 0.)
        self.assertLessEqual(candidate["test"]["false_alarm_rate"], .1)
        predictor = Predictor(candidate["model"])
        before = canonical(predictor.document)
        for _ in range(100):
            self.assertEqual(predictor.predict([5., 5.])["value"], "anomaly")
        self.assertEqual(before, canonical(predictor.document))

    def test_localization_scores_candidates_without_receiving_pose_labels(self):
        data = dataset("room-localization", n=32, dimension=36)
        model = train(data, epochs=25)
        report = evaluate(model, data.batches["test"])
        self.assertEqual(report["accuracy"], 1.)
        self.assertEqual(report["proposal_recall"], 1.)
        self.assertEqual(model["layers"][0]["weight"].__len__(), 36)

    def test_test_labels_never_change_fitted_parameters(self):
        original = dataset()
        changed = copy.deepcopy(original)
        changed.batches["test"].y = [1 - y for y in original.batches["test"].y]
        a = train(original, epochs=10)
        b = train(changed, epochs=10)
        self.assertEqual(a["layers"], b["layers"])
        self.assertEqual(a["mean"], b["mean"])
        self.assertEqual(a["novelty_limit"], b["novelty_limit"])

    def test_nonfinite_or_malformed_artifact_is_rejected(self):
        model = train(dataset("local-dynamics"))
        for mutate in (lambda m: m["std"].__setitem__(0, 0),
                       lambda m: m["weights"][0].__setitem__(0, np.inf),
                       lambda m: m.__setitem__("kind", "mlp")):
            broken = copy.deepcopy(model)
            mutate(broken)
            with self.assertRaises(ValueError):
                Predictor(broken)


if __name__ == "__main__":
    unittest.main()
