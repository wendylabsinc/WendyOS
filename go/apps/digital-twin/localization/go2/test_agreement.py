import unittest

import numpy as np

from agreement import comparison, decode, evaluate


class AgreementTests(unittest.TestCase):
    def test_inclusive_thresholds_across_angle_wrap(self):
        a = [0, 0, np.radians(175)]
        b = [.3, 0, np.radians(-175)]
        self.assertTrue(comparison(a, b)["agrees"])
        self.assertAlmostEqual(comparison(a, b)["heading_delta_deg"], 10)
        self.assertFalse(comparison(a, [.301, 0, b[2]])["agrees"])
        self.assertFalse(comparison(a, [0, 0, np.radians(-174.99)])["agrees"])

    def test_agreement_and_correctness_are_counted_separately(self):
        rgb = [[0,0,0], [1,0,0], [.2,0,0], [1,0,0]]
        lidar = [[.1,0,0], [1.1,0,0], [.4,0,0], [0,0,0]]
        self.assertEqual(evaluate(rgb, lidar, np.zeros((4,3))), dict(
            samples=4, agreed=3, both_correct_when_agreed=1, one_correct_when_agreed=1,
            neither_correct_when_agreed=1))

    def test_invalid_predictions(self):
        for raw in [[1,2,0,0], [float("nan"),2,1,0]]:
            with self.assertRaises(ValueError):
                decode(raw)
        with self.assertRaises(ValueError):
            comparison([0,0,0], [0,0,np.inf])


if __name__ == "__main__":
    unittest.main()
