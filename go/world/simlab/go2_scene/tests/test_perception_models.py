import unittest
from unittest.mock import Mock

import numpy as np

from go.world.simlab.go2_scene.perception_models import BoxDetection, load_models


class ModelContractTest(unittest.TestCase):
    def setUp(self):
        self.rgb = np.zeros((4, 7, 3), dtype=np.uint8)
        self.box = (1.5, 0.0, 6.0, 4.0)
        self.mask = np.zeros(self.rgb.shape[:2], dtype=bool)
        self.mask[1:4, 2:5] = True
        self.detector = Mock(provenance={"model": "other-detector", "revision": "v2"})
        self.segmenter = Mock(provenance={"model": "other-segmenter", "revision": "v5"})
        self.models = load_models("other-detector", "other-segmenter", "cpu",
                                  detector_factory=lambda name, device: self.detector,
                                  segmenter_factory=lambda name, device: self.segmenter)
        self.detector.detect.return_value = [BoxDetection("blue box", 0.7, self.box)]
        self.segmenter.segment.return_value = [self.mask]

    def test_injected_models_share_original_frame_and_coordinate_system(self):
        [result] = self.models.infer(self.rgb, [" BLUE  box ", "blue box"], threshold=0.5)
        self.assertEqual(result.label, "blue box")
        self.assertEqual(result.score, 0.7)
        self.assertEqual(result.box_xyxy, self.box)
        self.assertIs(result.mask, self.mask)
        self.detector.detect.assert_called_once_with(self.rgb, ("blue box",), 0.5)
        self.segmenter.segment.assert_called_once_with(self.rgb, [self.box])
        self.assertEqual(self.models.provenance["detector"]["revision"], "v2")
        self.assertEqual(self.models.provenance["segmenter"]["revision"], "v5")

    def test_empty_result_skips_image_encoding(self):
        self.detector.detect.return_value = []
        self.assertEqual(self.models.infer(self.rgb, ["box"]), [])
        self.segmenter.segment.assert_not_called()

    def test_mislabeled_or_misaligned_results_are_rejected(self):
        for item in (BoxDetection("box", 0.1, self.box),
                     BoxDetection("caption combining two classes", 0.7, self.box),
                     BoxDetection("box", 0.7, (0, 0, 1, 5))):
            self.detector.detect.return_value = [item]
            with self.subTest(item=item), self.assertRaises(ValueError):
                self.models.infer(self.rgb, ["box"])
        self.detector.detect.return_value = [BoxDetection("box", 0.7, self.box)]
        for masks in ([], [self.mask.T], [self.mask.astype(np.float32)], [self.mask, self.mask]):
            self.segmenter.segment.return_value = masks
            with self.assertRaises(ValueError):
                self.models.infer(self.rgb, ["box"])

    def test_labels_are_names_and_threshold_and_image_are_checked(self):
        for labels in ("box", [], [""], ["box. table"], [0]):
            with self.subTest(labels=labels), self.assertRaises(ValueError):
                self.models.infer(self.rgb, labels)
        for bad in (self.rgb[:, :, 0], self.rgb.astype(float), self.rgb[:0]):
            with self.assertRaises(ValueError):
                self.models.infer(bad, ["box"])
        for threshold in (-0.1, 1.2, float("nan")):
            with self.assertRaises(ValueError):
                self.models.infer(self.rgb, ["box"], threshold=threshold)


if __name__ == "__main__":
    unittest.main()
