"""Pinned COCO YOLO11n inference; deployment requires actual CUDA kernels."""
import ast
from collections import Counter
import hashlib
import json
from pathlib import Path
import tempfile
import time

import numpy as np
from PIL import Image


def suppress(boxes, scores, threshold=.45):
    order = np.argsort(-scores)
    keep = []
    while len(order):
        i = int(order[0]); keep.append(i)
        rest = order[1:]
        lo = np.maximum(boxes[i, :2], boxes[rest, :2])
        hi = np.minimum(boxes[i, 2:], boxes[rest, 2:])
        intersect = np.prod(np.maximum(0, hi-lo), axis=1)
        area = np.prod(np.maximum(0, boxes[:, 2:]-boxes[:, :2]), axis=1)
        iou = intersect / np.maximum(1e-9, area[i]+area[rest]-intersect)
        order = rest[iou <= threshold]
    return keep


def decode(output, names, source_size, input_size, confidence, iou=.45):
    """Decode person detections from the COCO export and reverse letterboxing."""
    values = np.asarray(output)[0]
    if values.shape[0] != 84 or len(names) != 80:
        raise ValueError('Expected 80-class COCO YOLO [1,84,N] output')
    if not np.isfinite(values).all():
        raise ValueError('Nonfinite detector output')
    width, height = source_size
    ratio = min(input_size/width, input_size/height)
    resized_w, resized_h = round(width*ratio), round(height*ratio)
    left, top = (input_size-resized_w)//2, (input_size-resized_h)//2
    classes = values[4:].argmax(axis=0)
    scores = values[4:].max(axis=0)
    # Require person to be the top class so a furniture detection cannot become a person.
    eligible = np.flatnonzero((classes == 0) & (scores >= confidence))
    if not len(eligible):
        return []
    boxes = values[:4, eligible].T.copy()
    center, size = boxes[:, :2].copy(), boxes[:, 2:].copy()
    boxes[:, :2], boxes[:, 2:] = center-size/2, center+size/2
    boxes[:, [0, 2]] = np.clip((boxes[:, [0, 2]]-left)/ratio, 0, width)
    boxes[:, [1, 3]] = np.clip((boxes[:, [1, 3]]-top)/ratio, 0, height)
    selected_classes, selected_scores = classes[eligible], scores[eligible]
    result = []
    for cls in np.unique(selected_classes):
        indices = np.flatnonzero(selected_classes == cls)
        for selected in suppress(boxes[indices], selected_scores[indices], iou):
            idx = indices[selected]
            if np.any(boxes[idx, 2:] <= boxes[idx, :2]):
                continue
            result.append({'class_id': int(cls), 'label': names[int(cls)],
                           'confidence': round(float(selected_scores[idx]), 4),
                           'xyxy': [round(float(v), 2) for v in boxes[idx]],
                           'coordinate_frame': 'source_image_pixels', 'distance_m': None})
    return sorted(result, key=lambda row: -row['confidence'])[:100]


class Detector:
    def __init__(self, model_path, confidence=.4, require_gpu=True):
        import onnxruntime as ort
        self.confidence = confidence
        if not .1 <= confidence <= .95:
            raise ValueError('Confidence must be .1 through .95')
        self.model_sha256 = hashlib.sha256(Path(model_path).read_bytes()).hexdigest()
        self.require_gpu = require_gpu
        provider = 'CUDAExecutionProvider' if require_gpu else 'CPUExecutionProvider'
        if provider not in ort.get_available_providers():
            raise RuntimeError('Required provider unavailable: '+provider)
        options = ort.SessionOptions()
        options.intra_op_num_threads = 2
        options.inter_op_num_threads = 1
        options.enable_profiling = require_gpu
        options.profile_file_prefix = str(Path(tempfile.gettempdir()) / 'go2-yolo-profile')
        self.session = ort.InferenceSession(str(model_path), sess_options=options,
                                           providers=[provider])
        self.session.disable_fallback()
        if self.session.get_providers()[0] != provider:
            raise RuntimeError('Requested inference provider failed to initialize')
        raw = ast.literal_eval(self.session.get_modelmeta().custom_metadata_map['names'])
        self.names = {int(k): str(v) for k, v in raw.items()}
        if len(self.names) != 80 or self.names.get(0) != 'person' or self.names.get(47) != 'apple':
            raise ValueError('Expected full COCO80 model, not a person-only export')
        self.input = self.session.get_inputs()[0]
        self.size = self.input.shape[-1]
        if self.input.shape != [1, 3, self.size, self.size] or not isinstance(self.size, int):
            raise ValueError('Fixed square image input required')
        self.gpu_evidence = None

    def predict(self, image):
        width, height = image.size
        ratio = min(self.size/width, self.size/height)
        w, h = round(width*ratio), round(height*ratio)
        padded = Image.new('RGB', (self.size, self.size), (114, 114, 114))
        padded.paste(image.resize((w, h), Image.Resampling.BILINEAR),
                     ((self.size-w)//2, (self.size-h)//2))
        tensor = np.ascontiguousarray(np.asarray(padded).transpose(2, 0, 1)[None], dtype=np.float32)/255
        started = time.monotonic()
        output = self.session.run(None, {self.input.name: tensor})[0]
        elapsed_ms = (time.monotonic()-started)*1000
        if self.require_gpu and self.gpu_evidence is None:
            profile = Path(self.session.end_profiling())
            events = json.loads(profile.read_text())
            nodes = [e['args'] for e in events if e.get('cat') == 'Node' and e.get('args', {}).get('provider')]
            counts = dict(Counter(n['provider'] for n in nodes))
            convolutions = [n for n in nodes if 'conv' in n.get('op_name', '').lower()]
            if not convolutions or any(n['provider'] != 'CUDAExecutionProvider' for n in convolutions):
                raise RuntimeError('CUDA convolution execution not verified; refusing CPU fallback')
            self.gpu_evidence = {'provider_node_counts': counts,
                                 'cuda_convolution_nodes': len(convolutions),
                                 'profile_sha256': hashlib.sha256(profile.read_bytes()).hexdigest()}
        return decode(output, self.names, image.size, self.size, self.confidence), elapsed_ms
