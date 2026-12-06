"""Pinned local models. Model output is evidence, never an action request."""

import io
import csv
import json
import logging
import shutil
import subprocess
from pathlib import Path

import numpy as np

YOLO = {"model": "webml/yolov8n", "revision": "85bc8d7ab30d4065a41909d756c42819b67b4388",
        "model_file": "onnx/yolov8n.onnx", "threshold": 0.35,
        "labels": ["person", "cat", "dog", "bird", "car", "bicycle", "chair", "couch", "bed",
                   "dining table", "tv", "laptop", "cell phone", "bottle", "cup", "sink",
                   "microwave", "oven", "refrigerator", "clock", "book", "backpack"]}
SOUND = ("rostrumstudios/yamnet", "8a60ee8ab77a3306461331f5011a1df603f4b38b")
SPEECH = ("Systran/faster-whisper-tiny", "d90ca5fe260221311c53c58e660288d3deb8d356")
VISION = ("HuggingFaceTB/SmolVLM-256M-Instruct", "d039ab0d4b9311b617e8ffec1d06c8464364aeb3")


class AcceleratorPending(RuntimeError):
    pass


class Detector:
    def __init__(self, accelerator="auto"):
        # Reuse the agent's validated ONNX decoder and CPU/TensorRT parity checks.
        import worker
        binary = shutil.which("wendy-perception")
        plan = {"requested": accelerator, "candidates": ["cpu"], "reason": "agent accelerator planner unavailable"}
        if binary:
            process = subprocess.run([binary, "--accelerator-plan", accelerator], check=True,
                                     capture_output=True, timeout=160, text=True)
            plan = json.loads(process.stdout)
        elif accelerator == "tensorrt":
            raise RuntimeError("TensorRT requires the agent accelerator planner")
        worker.emit = lambda value: logging.info("detector accelerator: %s", json.dumps(value))
        self.worker = worker.YOLODetector(dict(YOLO, accelerator_plan=plan))
        self.worker.accelerator.start()

    def __call__(self, image):
        import av
        result = self.worker(av.VideoFrame.from_ndarray(image, format="bgr24"))
        if result is None:
            raise AcceleratorPending("detector accelerator is not ready")
        return result

    @property
    def engine(self):
        return self.worker.provenance.get("engine", "unknown")

    def close(self):
        self.worker.accelerator.stop()


class Sound:
    def __init__(self):
        import onnxruntime as ort
        from huggingface_hub import hf_hub_download
        repo, revision = SOUND
        model = hf_hub_download(repo, "yamnet.onnx", revision=revision, token=False)
        labels = hf_hub_download(repo, "yamnet_class_map.csv", revision=revision, token=False)
        with open(labels) as file:
            self.names = [row["display_name"] for row in csv.DictReader(file)]
        options = ort.SessionOptions()
        options.intra_op_num_threads = 2
        options.inter_op_num_threads = 1
        self.session = ort.InferenceSession(model, sess_options=options, providers=["CPUExecutionProvider"])

    def __call__(self, pcm):
        outputs = self.session.run(None, {self.session.get_inputs()[0].name: np.asarray(pcm, np.float32)})
        # The graph includes waveform preprocessing and independent class scores.
        scores = outputs[0].mean(axis=0)
        if scores.shape != (len(self.names),) or not np.isfinite(scores).all():
            raise ValueError("invalid sound model output")
        return [{"label": self.names[int(index)], "score": float(scores[index])}
                for index in np.argsort(-scores)[:5]]


class Speech:
    def __init__(self):
        from faster_whisper import WhisperModel
        from huggingface_hub import snapshot_download
        repo, revision = SPEECH
        path = snapshot_download(repo, revision=revision, allow_patterns=["*.json", "*.bin", "vocabulary.*"], token=False)
        self.model = WhisperModel(path, device="cpu", compute_type="int8", cpu_threads=2, num_workers=1)

    def __call__(self, pcm):
        segments, info = self.model.transcribe(pcm, beam_size=1, vad_filter=True,
                                             condition_on_previous_text=False, no_speech_threshold=0.6)
        return [{"start": part.start, "end": part.end, "text": part.text.strip(),
                 "avg_logprob": part.avg_logprob, "no_speech_prob": part.no_speech_prob}
                for part in segments if part.no_speech_prob < 0.6 and part.avg_logprob > -1.0]


class Vision:
    def __init__(self):
        import torch
        from transformers import AutoModelForImageTextToText, AutoProcessor
        torch.set_num_threads(2)
        self.torch = torch
        repo, revision = VISION
        self.processor = AutoProcessor.from_pretrained(repo, revision=revision, token=False, trust_remote_code=False)
        self.processor.image_processor.size = {"longest_edge": 512}
        self.processor.image_processor.do_image_splitting = False
        self.model = AutoModelForImageTextToText.from_pretrained(repo, revision=revision, token=False,
                                                                trust_remote_code=False, torch_dtype=torch.float32)
        self.model.train(False)

    def __call__(self, current, previous=None):
        from PIL import Image
        images = [Image.open(io.BytesIO(raw)).convert("RGB") for raw in ([previous, current] if previous else [current])]
        prompt = "What visibly changed between these images?" if previous else "Describe this image."
        content = [{"type": "image"} for _ in images] + [{"type": "text", "text": prompt}]
        text = self.processor.apply_chat_template([{"role": "user", "content": content}], add_generation_prompt=True)
        # A whole-room check gets one 512 px view per image. The checkpoint's
        # default expands each image to 2048 px and many crops, which is too
        # expensive for periodic edge inference. Cropped detail checks can be
        # requested separately using their own retained keyframes.
        inputs = self.processor(text=text, images=images, return_tensors="pt")
        with self.torch.inference_mode():
            generated = self.model.generate(**inputs, max_new_tokens=64, do_sample=False)
        return self.processor.batch_decode(generated[:, inputs["input_ids"].shape[1]:], skip_special_tokens=True)[0].strip()
