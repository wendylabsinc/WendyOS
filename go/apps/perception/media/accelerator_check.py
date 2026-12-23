"""Build/validate the pinned detector engine, then measure actual GPU inference."""

import argparse
import json
from pathlib import Path
import statistics
import time

import av
import cv2

from .core import keyframe
from .models import Detector


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--fixtures", required=True)
    args = parser.parse_args()
    image = cv2.imread(str(Path(args.fixtures)/"cats.jpg"))
    if image is None:
        raise ValueError("missing cats fixture")
    _, image = keyframe(image)
    frame = av.VideoFrame.from_ndarray(image, format="bgr24")
    model = Detector("tensorrt")
    started, reported = time.monotonic(), 0
    try:
        while time.monotonic()-started < 2000:
            result = model.worker(frame)
            status = model.worker.accelerator.status()
            if result is not None:
                break
            if time.monotonic()-reported > 15:
                print(json.dumps({"elapsed_seconds": round(time.monotonic()-started, 1), "accelerator": status}), flush=True)
                reported = time.monotonic()
            time.sleep(.5)
        else:
            raise TimeoutError("TensorRT did not become ready")
        if model.engine != "tensorrt" or not any(item["label"] == "cat" for item in result):
            raise AssertionError("GPU detector did not produce the expected fixture prediction")
        times = []
        for _ in range(30):
            at = time.monotonic()
            model(image)
            times.append((time.monotonic()-at)*1000)
        print(json.dumps({"passed": True, "origin": "replayed", "engine": model.engine,
                          "frame_ms_median": round(statistics.median(times), 2),
                          "frame_ms_p95": round(sorted(times)[28], 2), "samples": len(times),
                          "accelerator": model.worker.accelerator.status()}), flush=True)
    finally:
        model.close()


if __name__ == "__main__":
    main()
