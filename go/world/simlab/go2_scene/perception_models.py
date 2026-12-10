"""Box detection and prompted segmentation on original-resolution RGB frames."""

from collections.abc import Sequence
from dataclasses import dataclass
import hashlib
from pathlib import Path
from typing import Protocol

import numpy as np


DETECTOR_MODEL = "IDEA-Research/grounding-dino-tiny"
SEGMENTER_MODEL = "facebook/sam3"
SAM2_MODEL = "facebook/sam2.1-hiera-tiny"
SAM2_REVISION = Path(__file__).with_name("sam2-revision.txt").read_text().strip()
_REVISIONS = {
    DETECTOR_MODEL: "a2bb814dd30d776dcf7e30523b00659f4f141c71",
    SAM2_MODEL: SAM2_REVISION,
    SEGMENTER_MODEL: Path(__file__).with_name("sam3-revision.txt").read_text().strip(),
}
Box = tuple[float, float, float, float]


@dataclass(frozen=True)
class BoxDetection:
    label: str
    score: float
    box_xyxy: Box


@dataclass(frozen=True)
class Detection(BoxDetection):
    mask: np.ndarray


class Detector(Protocol):
    provenance: dict[str, str]

    def detect(self, rgb: np.ndarray, labels: Sequence[str], threshold: float) -> list[BoxDetection]: ...


class Segmenter(Protocol):
    provenance: dict[str, str]

    def segment(self, rgb: np.ndarray, boxes_xyxy: Sequence[Box]) -> list[np.ndarray]: ...


def normalize_labels(labels):
    if (not isinstance(labels, Sequence) or isinstance(labels, str)
            or not all(isinstance(label, str) for label in labels)):
        raise ValueError("supply a sequence of object names")
    names = tuple(dict.fromkeys(" ".join(label.lower().split()) for label in labels))
    if not names or any(not name or "." in name for name in names):
        raise ValueError("each object name must be nonempty and contain no periods")
    return names


@dataclass
class PerceptionModels:
    detector: Detector
    segmenter: Segmenter

    @property
    def provenance(self):
        return {"detector": self.detector.provenance, "segmenter": self.segmenter.provenance}

    def infer(self, rgb, labels, *, threshold=0.25, max_detections=None):
        if (not isinstance(rgb, np.ndarray) or rgb.dtype != np.uint8 or rgb.ndim != 3
                or rgb.shape[2] != 3 or min(rgb.shape[:2]) == 0):
            raise ValueError("expected a nonempty H×W×3 uint8 RGB image")
        if not 0 < threshold <= 1:
            raise ValueError("threshold must be in (0, 1]")
        names = normalize_labels(labels)
        if not rgb.flags.writeable or not rgb.flags.c_contiguous:
            rgb = rgb.copy(order="C")
        found = self.detector.detect(rgb, names, threshold)
        if max_detections is not None:
            found = found[:max_detections]
        if not found:
            return []
        h, w = rgb.shape[:2]
        for item in found:
            x1, y1, x2, y2 = item.box_xyxy
            if (item.label not in names or not threshold <= item.score <= 1
                    or not (0 <= x1 < x2 <= w and 0 <= y1 < y2 <= h)):
                raise ValueError("detector returned an invalid label, score or box")
        boxes = [item.box_xyxy for item in found]
        masks = self.segmenter.segment(rgb, boxes)
        results = []
        for item, mask in zip(found, masks, strict=True):
            if mask.dtype != np.bool_ or mask.shape != (h, w):
                raise ValueError("segmenter must return a boolean H×W mask per box")
            results.append(Detection(item.label, item.score, item.box_xyxy, mask))
        return results


def _source(model):
    if Path(model).is_dir():
        return model, None
    name, separator, revision = model.partition("@")
    return name, revision if separator else _REVISIONS.get(name)


def _provenance(name, revision):
    if revision is None:
        # Transformers gives local directories no Hub revision. Identify local
        # weights and preprocessing together, including any sharded weights.
        digest = hashlib.sha256()
        files = sorted(path for path in Path(name).iterdir()
                       if path.suffix in {".safetensors", ".json", ".txt"})
        for path in files:
            with path.open("rb") as handle:
                digest.update(path.name.encode() + b"\0")
                digest.update(hashlib.file_digest(handle, "sha256").digest())
        revision = "sha256:" + digest.hexdigest()
    return {"model": name, "revision": revision}


class GroundingDinoDetector:
    """Score each requested phrase using its mean token probability per box."""

    def __init__(self, model, device, *, local_files_only=False):
        from transformers import GroundingDinoForObjectDetection, GroundingDinoProcessor

        self.device = device
        name, revision = _source(model)
        self.model = GroundingDinoForObjectDetection.from_pretrained(
            name, revision=revision, use_safetensors=True, local_files_only=local_files_only
        ).to(device).train(False)
        self.provenance = {**_provenance(name, self.model.config._commit_hash), "device": str(device)}
        self.processor = GroundingDinoProcessor.from_pretrained(
            name, revision=self.model.config._commit_hash, backend="torchvision", local_files_only=local_files_only
        )

    def detect(self, rgb, labels, threshold):
        import torch
        from torchvision.ops import batched_nms, box_convert

        caption = ". ".join(labels) + "."
        inputs = self.processor(images=rgb, text=caption, return_tensors="pt").to(self.device)
        # The tokenizer offsets map arbitrary multi-word labels to the exact
        # trained text logits, so a predicted label always belongs to the caller.
        offsets = self.processor.tokenizer(caption, return_offsets_mapping=True)["offset_mapping"]
        if len(offsets) > self.model.config.max_text_len:
            raise ValueError("object names exceed Grounding DINO's text-token limit")
        with torch.inference_mode():
            output = self.model(**inputs)
        probs = output.logits[0].cpu().sigmoid()
        phrase_scores = []
        start = 0
        for label in labels:
            end = start + len(label)
            tokens = [i for i, (lo, hi) in enumerate(offsets) if lo < hi and lo >= start and hi <= end]
            if not tokens:
                raise ValueError(f"object name has no tokens: {label!r}")
            phrase_scores.append(probs[:, tokens].mean(1))
            start = end + 2
        scores, classes = torch.stack(phrase_scores, dim=1).max(1)
        h, w = rgb.shape[:2]
        boxes = box_convert(output.pred_boxes[0].cpu(), "cxcywh", "xyxy") * torch.tensor([w, h, w, h])
        boxes[:, ::2].clamp_(0, w)
        boxes[:, 1::2].clamp_(0, h)
        valid = ((scores >= threshold) & (boxes[:, 2] > boxes[:, 0]) & (boxes[:, 3] > boxes[:, 1]))
        boxes, scores, classes = boxes[valid], scores[valid], classes[valid]
        keep = batched_nms(boxes, scores, classes, iou_threshold=0.5)
        return [BoxDetection(labels[classes[i]], float(scores[i]), tuple(boxes[i].tolist())) for i in keep]


class BoxPromptSegmenter:
    """Encode the RGB image once and decode one mask per detector box."""

    def segment(self, rgb, boxes_xyxy):
        import torch

        if not boxes_xyxy:
            return []
        inputs = self.processor(images=rgb, input_boxes=[[list(box) for box in boxes_xyxy]],
                                return_tensors="pt").to(self.device)
        results = []
        original_sizes = inputs["original_sizes"].cpu()
        with torch.inference_mode():
            embeddings = self.model.get_image_embeddings(inputs["pixel_values"])
            # The decoder broadcasts image features per box. Bound peak accelerator
            # memory when a crowded frame or low threshold returns many boxes.
            for prompts in inputs["input_boxes"].split(16, dim=1):
                output = self.model(image_embeddings=embeddings, input_boxes=prompts, multimask_output=False)
                masks = self.processor.post_process_masks(output.pred_masks.cpu(), original_sizes)[0]
                results.extend(mask[0].numpy() for mask in masks)
        return results


class Sam3Segmenter(BoxPromptSegmenter):

    def __init__(self, model, device):
        from transformers import Sam3TrackerConfig, Sam3TrackerModel, Sam3TrackerProcessor

        self.device = device
        name, revision = _source(model)
        # The Hub checkpoint nests the tracker config inside a video config.
        # Resolve the revision before Transformers extracts that subconfig.
        config, _ = Sam3TrackerConfig.get_config_dict(name, revision=revision)
        revision = config.get("_commit_hash")
        self.model = Sam3TrackerModel.from_pretrained(
            name, revision=revision, use_safetensors=True
        ).to(device).eval()
        self.processor = Sam3TrackerProcessor.from_pretrained(name, revision=revision)
        self.provenance = {**_provenance(name, revision), "device": str(device)}


class Sam2Segmenter(BoxPromptSegmenter):
    def __init__(self, model, device, *, local_files_only=False):
        from transformers import Sam2Model, Sam2Processor

        self.device = device
        name, revision = _source(model)
        self.model = Sam2Model.from_pretrained(
            name, revision=revision, use_safetensors=True, local_files_only=local_files_only
        ).to(device).eval()
        revision = self.model.config._commit_hash
        self.processor = Sam2Processor.from_pretrained(name, revision=revision, local_files_only=local_files_only)
        self.provenance = {**_provenance(name, revision), "device": device}


def load_models(detector_model=DETECTOR_MODEL, segmenter_model=SEGMENTER_MODEL, device="auto", *,
                detector_factory=GroundingDinoDetector, segmenter_factory=Sam3Segmenter):
    if device == "auto":
        import torch
        if torch.cuda.is_available():
            device = "cuda"
        elif torch.backends.mps.is_available():
            device = "mps"
        else:
            device = "cpu"
    return PerceptionModels(detector_factory(detector_model, device), segmenter_factory(segmenter_model, device))
