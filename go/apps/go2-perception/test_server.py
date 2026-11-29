"""Regression checks for the mask evidence used by the live object finder."""

import io
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

import numpy as np
from PIL import Image

from server import SAM2_MODEL, SEGMENTER_MODEL, locate, service_models


class SegmenterSelectionTest(unittest.TestCase):
    @patch("server.GroundingDinoDetector")
    @patch("server.Sam2Segmenter")
    @patch("server.Sam3Segmenter")
    def test_prefers_sam3_and_falls_back_to_sam2(self, sam3, sam2, detector):
        models, socket = service_models()
        self.assertEqual(socket, "grounding-sam3.sock")
        self.assertIs(models.segmenter, sam3.return_value)
        sam3.assert_called_once_with(SEGMENTER_MODEL, "cpu")
        sam2.assert_not_called()
        sam3.side_effect = OSError("uncached checkpoint")
        models, socket = service_models()
        self.assertEqual(socket, "grounding.sock")
        self.assertIs(models.segmenter, sam2.return_value)
        sam2.assert_called_once_with(SAM2_MODEL, "cpu")
        self.assertIs(models.detector, detector.return_value)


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
