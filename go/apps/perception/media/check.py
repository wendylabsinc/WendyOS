"""Exercise real models with explicitly replayed fixtures on the target device."""

import argparse
import json
from pathlib import Path
import time
import uuid
import wave

import cv2
import numpy as np

from . import models
from .core import Sample, keyframe, wav_bytes
from .runtime import Client


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--fixtures", required=True)
    parser.add_argument("--api")
    args = parser.parse_args()
    client = Client(args.api) if args.api else None
    epoch = uuid.uuid4().hex
    root = Path(args.fixtures)
    image = cv2.imread(str(root/"cats.jpg"))
    if image is None:
        raise ValueError("cats.jpg fixture missing")
    frame_bytes, image = keyframe(image)
    with wave.open(str(root/"jfk.wav"), "rb") as reader:
        if reader.getframerate() != 16000 or reader.getnchannels() != 1 or reader.getsampwidth() != 2:
            raise ValueError("speech fixture must be 16 kHz PCM16 mono")
        pcm = np.frombuffer(reader.readframes(reader.getnframes()), "<i2").astype(np.float32)/32768
    refs = {"video": [], "audio": []}
    if client:
        refs["video"] = [client.evidence("frames", frame_bytes)]
        refs["audio"] = [client.evidence("audio", wav_bytes(pcm[offset:offset+64000]))
                         for offset in range(0, len(pcm), 64000)]
    results = {}
    for kind, factory, value, prop, model_id, revision in (
            ("detector", models.Detector, image, "objects", models.YOLO["model"], models.YOLO["revision"]),
            ("sound", models.Sound, pcm[:32000], "sound", *models.SOUND),
            ("speech", models.Speech, pcm, "transcript", *models.SPEECH),
            ("vision", models.Vision, frame_bytes, "description", *models.VISION)):
        loaded = time.monotonic()
        model = factory()
        load_seconds = time.monotonic()-loaded
        acquired = time.time()
        started = time.monotonic()
        result = model(value)
        seconds = time.monotonic()-started
        if kind == "detector" and not any(x["label"] == "cat" for x in result):
            raise AssertionError("detector did not find the cat fixture")
        if kind == "sound" and not any("speech" in x["label"].lower() for x in result):
            raise AssertionError("sound classifier did not recognize the speech fixture")
        if kind == "speech" and "country" not in " ".join(x["text"].lower() for x in result):
            raise AssertionError("transcription did not contain the fixture's expected word")
        if kind == "vision" and (not result or len(result) > 4000):
            raise AssertionError("description empty or unbounded")
        results[kind] = {"load_seconds": round(load_seconds, 3), "inference_seconds": round(seconds, 3),
                         "result": result, "engine": getattr(model, "engine", "cpu")}
        if client:
            if kind == "vision":
                revision += "/single512-v1"
            source = "media-check-video" if kind in ("detector", "vision") else "media-check-audio"
            item = Sample(source, "verification-"+epoch, "replayed", epoch, 1, acquired, None, 0, media_time_ms=0)
            client.emit(item, prop, result if isinstance(result, str) else json.dumps(result), model_id, revision,
                        refs["video"] if source.endswith("video") else refs["audio"], ttl=60000, uncertain=kind == "vision")
        print(json.dumps({"kind": kind, **results[kind]}, allow_nan=False), flush=True)
        if hasattr(model, "close"):
            model.close()
        del model
    print(json.dumps({"passed": True, "origin": "replayed", "run": epoch,
                      "durable_recording": client is not None, "models": list(results)}), flush=True)


if __name__ == "__main__":
    main()
