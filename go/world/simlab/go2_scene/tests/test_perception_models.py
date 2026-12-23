from importlib.util import find_spec
import tempfile
import unittest
from unittest.mock import Mock, patch

import numpy as np

from go.world.simlab.go2_scene.perception_models import BoxDetection, Sam3Segmenter, load_models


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


@unittest.skipUnless(find_spec("transformers"), "requires the perception dependencies")
class Sam3SegmenterTest(unittest.TestCase):
    def test_box_batches_share_one_encoding_and_restore_original_size(self):
        from transformers import Sam3ImageProcessor, Sam3TrackerConfig, Sam3TrackerModel, Sam3TrackerProcessor

        # Exercise the actual processor and decoder without downloading gated weights.
        config = Sam3TrackerConfig(
            vision_config=dict(
                backbone_config=dict(image_size=112, patch_size=14, hidden_size=32, intermediate_size=64,
                                     num_hidden_layers=1, num_attention_heads=4, window_size=4,
                                     global_attn_indexes=[0]),
                fpn_hidden_size=32, scale_factors=[4.0, 2.0, 1.0],
                backbone_feature_sizes=[[32, 32], [16, 16], [8, 8]],
            ),
            prompt_encoder_config=dict(image_size=112, patch_size=14, hidden_size=32),
            mask_decoder_config=dict(hidden_size=32, mlp_dim=64, num_attention_heads=4, iou_head_hidden_dim=32),
        )
        with tempfile.TemporaryDirectory() as checkpoint:
            Sam3TrackerModel(config).save_pretrained(checkpoint)
            processor = Sam3TrackerProcessor(Sam3ImageProcessor(size={"height": 112, "width": 112}))
            processor.save_pretrained(checkpoint)
            segmenter = Sam3Segmenter(checkpoint, "cpu")
        rgb = np.zeros((83, 149, 3), dtype=np.uint8)
        boxes = [(i, 2, i + 16, 70) for i in range(17)]
        with patch.object(segmenter.model, "get_image_embeddings",
                          wraps=segmenter.model.get_image_embeddings) as encode:
            masks = segmenter.segment(rgb, boxes)
            encode.assert_called_once()
        self.assertEqual(len(masks), len(boxes))
        for mask in masks:
            self.assertEqual(mask.shape, rgb.shape[:2])
            self.assertEqual(mask.dtype, np.bool_)
        np.testing.assert_array_equal(masks[-1], segmenter.segment(rgb, boxes[-1:])[0])


if __name__ == "__main__":
    unittest.main()
