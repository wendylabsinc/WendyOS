"""Run capture, concurrent inference, retention and state against replay files."""

import argparse
import json
import logging
from pathlib import Path
import tempfile
import threading
import urllib.parse
import urllib.request
import uuid
import wave

import av
import cv2
import numpy as np

from .core import wav_bytes
from .runtime import Client, Runtime


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--fixtures", required=True)
    parser.add_argument("--api", default="http://127.0.0.1:8098")
    parser.add_argument("--cameras", type=int, default=1)
    parser.add_argument("--microphones", type=int, default=1)
    parser.add_argument("--seconds", type=int, default=60)
    parser.add_argument("--require-tensorrt", action="store_true")
    args = parser.parse_args()
    if not 1 <= args.cameras <= 8 or not 1 <= args.microphones <= 4 or not 30 <= args.seconds <= 600:
        parser.error("requires 1..8 cameras, 1..4 microphones and 30..600 seconds")
    logging.basicConfig(level=logging.INFO, format="%(asctime)s %(name)s %(message)s")
    epoch = uuid.uuid4().hex
    entity = "pipeline-check-"+epoch
    client = Client(args.api)
    with tempfile.TemporaryDirectory(prefix="perception-replay-") as temporary:
        root = Path(temporary)
        image = cv2.imread(str(Path(args.fixtures)/"cats.jpg"))
        if image is None:
            raise ValueError("missing cats fixture")
        image = cv2.resize(image, (640, 480))
        with av.open(str(root/"static.mp4"), "w") as output:
            stream = output.add_stream("libx264", rate=2)
            stream.width, stream.height, stream.pix_fmt = 640, 480, "yuv420p"
            stream.options = {"preset": "ultrafast", "crf": "18", "threads": "1"}
            for _ in range(args.seconds*2):
                for packet in stream.encode(av.VideoFrame.from_ndarray(image, format="bgr24")):
                    output.mux(packet)
            for packet in stream.encode():
                output.mux(packet)
        with wave.open(str(Path(args.fixtures)/"jfk.wav"), "rb") as reader:
            pcm = np.frombuffer(reader.readframes(reader.getnframes()), "<i2").astype(np.float32)/32768
        repeated = np.tile(np.concatenate([pcm, np.zeros(32000, np.float32)]), args.seconds//10+1)[:16000*args.seconds]
        (root/"speech.wav").write_bytes(wav_bytes(repeated))
        config = {"version": 1, "describe_every_seconds": 10,
                  "video": [{"id": f"replay-video-{index}-"+epoch, "entity": entity, "kind": "replay", "path": str(root/"static.mp4"), "fps": 2} for index in range(args.cameras)],
                  "audio": [{"id": f"replay-audio-{index}-"+epoch, "entity": entity, "kind": "replay", "path": str(root/"speech.wav"), "fps": 2} for index in range(args.microphones)]}
        runtime = Runtime(config, client)
        timer = threading.Timer(args.seconds+max(25, 30*args.cameras), runtime.stop.set)
        timer.start()
        try:
            code = runtime.run()
        finally:
            timer.cancel()
        query = urllib.parse.urlencode({"entity": entity, "limit": 100})
        headers = {"Authorization": "Bearer "+client.token} if client.token else {}
        with urllib.request.urlopen(urllib.request.Request(args.api+"/v1/state?"+query, headers=headers), timeout=10) as response:
            states = json.load(response)["states"]
        properties = {state["observation"]["property"] for state in states}
        required = {"objects", "object_counts", "reference_change", "motion", "sound", "speech_present", "transcript", "description"}
        problems = []
        if code:
            problems.append("a worker failed")
        if not required.issubset(properties):
            problems.append("missing properties: "+", ".join(sorted(required-properties)))
        if runtime.stats["video_samples"] < 20 or runtime.stats["audio_samples"] < 20 or runtime.stats["transcripts"] < 2:
            problems.append("insufficient concurrent throughput")
        if args.require_tensorrt and runtime.stats["video_tensorrt_samples"] < 20:
            problems.append("GPU inference was not exercised")
        if any(value for name, value in runtime.stats.items() if name.endswith("_errors")):
            problems.append("processing errors occurred")
        if sum(state["observation"]["property"] == "object_counts" and state["stable_samples"] >= 5 for state in states) != args.cameras:
            problems.append("stationary scene continuity was not retained")
        if sum(state["observation"]["property"] == "sound" for state in states) != args.microphones:
            problems.append("an audio source was starved")
        if any(state["observation"]["origin"] != "replayed" for state in states):
            problems.append("replay origin was lost")
        report = {"passed": not problems, "entity": entity, "origin": "replayed", "statistics": dict(runtime.stats),
                  "video_dropped": runtime.video.dropped, "audio_dropped": runtime.audio.dropped,
                  "utterances_dropped": runtime.transcribe.dropped, "problems": problems}
        print(json.dumps(report), flush=True)
        if problems:
            raise SystemExit(1)


if __name__ == "__main__":
    main()
