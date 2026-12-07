import unittest

import numpy as np

from wendy_learning.contracts import FAMILIES
from wendy_learning.features import tactile_descriptor
from wendy_learning.fixtures import extract, sensor_example


class FeatureTests(unittest.TestCase):
    def test_sensor_transforms_are_finite_and_repeatable(self):
        for family in FAMILIES:
            with self.subTest(family=family):
                media, _ = sensor_example(family, np.random.default_rng(42), 1, "test")
                values, names, version = extract(family, media)
                again, again_names, again_version = extract(family, media)
                np.testing.assert_array_equal(values, again)
                self.assertTrue(np.isfinite(values).all())
                self.assertEqual(values.shape[-1], len(names))
                self.assertEqual((names, version), (again_names, again_version))

    def test_tactile_gap_does_not_become_a_valid_contact_window(self):
        with self.assertRaisesRegex(ValueError, "gap"):
            tactile_descriptor([[1.], [1.], [1.], [1.]], [0, 1000000, 2000000, 9000000], ["force"], ["N"])


if __name__ == "__main__":
    unittest.main()
