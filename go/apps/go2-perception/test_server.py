"""Regression checks for the mask evidence used by the live object finder."""

import io
from types import SimpleNamespace
import unittest
from unittest.mock import Mock

import numpy as np
from PIL import Image

from server import locate


class GroundedColorTest(unittest.TestCase):
    def test_blue_qualifier_requires_blue_on_each_segmented_object(self):
        rgb = np.full((100, 160, 3), [15, 40, 190], dtype=np.uint8)
        rgb[10:80, 10:50] = [180, 160, 141]
        frame = io.BytesIO()
        Image.fromarray(rgb).save(frame, format="JPEG")
        candidates = []
        for left in (10, 65, 110):
            mask = np.zeros(rgb.shape[:2], dtype=bool)
            mask[10:80, left:left + 40] = True
            candidates.append(SimpleNamespace(label="blue chair", mask=mask,
                                              box_xyxy=(left, 10, left + 40, 80)))
        models = Mock()
        models.infer.return_value = candidates
        result = locate(models, frame.getvalue(), "blue chair")
        self.assertEqual([obj["box"] for obj in result["objects"]],
                         [[406, 100, 656, 800], [688, 100, 938, 800]])
        models.infer.return_value = candidates[:1]
        self.assertEqual(locate(models, frame.getvalue(), "blue chair"), {"objects": []})


if __name__ == "__main__":
    unittest.main()
