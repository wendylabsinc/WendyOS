"""Input readers publish into bounded queues independently of model work."""

import json
import math
import os
from pathlib import Path
import time
import uuid
import wave

import cv2
import numpy as np

from .core import Sample


def load_config(path):
    raw = Path(path).read_bytes()
    if len(raw) > 65536:
        raise ValueError("media configuration exceeds 64 KiB")
    config = json.loads(raw)
    if set(config) - {"version", "video", "audio", "describe_every_seconds", "accelerator"} or config.get("version") != 1:
        raise ValueError("unknown media configuration field or version")
    if config.get("accelerator", "auto") not in ("auto", "cpu", "tensorrt"):
        raise ValueError("accelerator must be auto, cpu or tensorrt")
    interval = config.setdefault("describe_every_seconds", 60)
    if not isinstance(interval, (float, int)) or not math.isfinite(interval) or not 5 <= interval <= 3600:
        raise ValueError("describe_every_seconds must be 5..3600")
    ids = set()
    for kind, allowed, limit in (("video", {"replay", "v4l2", "rtsp"}, 8), ("audio", {"replay", "microphone"}, 4)):
        sources = config.setdefault(kind, [])
        if not isinstance(sources, list) or len(sources) > limit:
            raise ValueError("too many media sources")
        for source in sources:
            if set(source) - {"id", "entity", "kind", "path", "url_env", "device", "clock_error_ms", "fps"}:
                raise ValueError("unknown media source field")
            if source.get("kind") not in allowed:
                raise ValueError("unsupported media source kind")
            for name in ("id", "entity"):
                value = source.get(name)
                if not isinstance(value, str) or not value or len(value) > 200 or any(ord(c) < 32 for c in value):
                    raise ValueError("media sources need bounded id and entity")
            if source["id"] in ids:
                raise ValueError("duplicate media source id")
            ids.add(source["id"])
            error = source.get("clock_error_ms")
            if error is not None and (not isinstance(error, (int, float)) or not math.isfinite(error) or not 0 <= error <= 86400000):
                raise ValueError("invalid source clock error")
            fps = source.setdefault("fps", 2)
            if not isinstance(fps, (int, float)) or not math.isfinite(fps) or not .1 <= fps <= 10:
                raise ValueError("video fps must be 0.1..10")
            if source["kind"] in ("replay", "v4l2") and not isinstance(source.get("path"), str):
                raise ValueError("file and V4L2 sources require path")
            if source["kind"] == "rtsp" and not source.get("url_env"):
                raise ValueError("RTSP sources require a URL environment variable name")
    if sum(source["fps"] for source in config["video"]) > 16:
        raise ValueError("combined video sampling rate must not exceed 16 fps")
    return config


def sample(source, epoch, sequence, at, payload, **kw):
    replay = source["kind"] == "replay"
    return Sample(source["id"], source["entity"], "replayed" if replay else "measured", epoch,
                  sequence, at, payload, 0 if replay else source.get("clock_error_ms"), **kw)


def bounded_image(image):
    if image.ndim != 3 or max(image.shape[:2]) > 8192:
        raise ValueError("unsupported camera dimensions")
    scale = min(1., 640 / max(image.shape[:2]))
    return cv2.resize(image, (round(image.shape[1]*scale), round(image.shape[0]*scale)))


def video(source, queue, stop, status):
    """Reconnect live sources with a new epoch; replay EOF stays EOF."""
    while not stop.is_set():
        epoch = uuid.uuid4().hex
        try:
            if source["kind"] == "v4l2":
                import wendyframes
                next_at = 0
                sequence = 0
                for frame, skipped in wendyframes.resilient_frames(source["path"], "v4l2:"+source["path"], 0, 1):
                    if stop.is_set():
                        return
                    now = time.time()
                    if now < next_at:
                        continue
                    next_at = now + 1/source["fps"]
                    sequence += 1
                    inputs = [dict(ref, retained=False) for ref in frame.input_refs()]
                    queue.put(sample(source, epoch, sequence, now, bounded_image(frame.image), inputs=inputs,
                                     dropped=skipped + frame.dropped_before))
            else:
                import av
                replay = source["kind"] == "replay"
                uri = source["path"] if replay else os.environ.get(source["url_env"], "")
                if not uri or (not replay and not uri.startswith(("rtsp://", "rtsps://"))):
                    raise ValueError("input path or RTSP environment variable missing")
                options = {} if replay else {"rtsp_transport": "tcp", "fflags": "nobuffer"}
                with av.open(uri, options=options, timeout=(5., 5.)) as container:
                    anchor, media_anchor, sequence, next_pts = time.time(), None, 0, -1.
                    for frame in container.decode(video=0):
                        if stop.is_set():
                            return
                        pts = float(frame.pts * frame.time_base) if frame.pts is not None else None
                        if replay and pts is None:
                            raise ValueError("replay frame has no source timestamp")
                        if media_anchor is None:
                            media_anchor = pts or 0
                        offset = pts - media_anchor if replay else time.time() - anchor
                        if offset < next_pts:
                            continue
                        next_pts = offset + 1/source["fps"]
                        if replay and stop.wait(max(0, anchor+offset-time.time())):
                            return
                        sequence += 1
                        queue.put(sample(source, epoch, sequence, anchor+offset if replay else time.time(),
                                         bounded_image(frame.to_ndarray(format="bgr24")),
                                         media_time_ms=offset*1000 if replay else None))
            status(source, "eof" if source["kind"] == "replay" else "disconnected")
            if source["kind"] == "replay":
                return
        except Exception as exc:
            # Backend exceptions can contain a camera password. Report its class.
            status(source, type(exc).__name__)
            if source["kind"] == "replay":
                return
        if stop.wait(2):
            return


def audio(source, queue, stop, status):
    while not stop.is_set():
        epoch, sequence = uuid.uuid4().hex, 0
        try:
            if source["kind"] == "replay":
                with wave.open(source["path"], "rb") as reader:
                    if reader.getsampwidth() != 2 or reader.getframerate() != 16000 or reader.getnchannels() not in (1, 2):
                        raise ValueError("audio replay requires 16 kHz PCM16 mono or stereo WAV")
                    anchor, offset = time.time(), 0
                    while not stop.is_set():
                        raw = reader.readframes(32000)
                        pcm = np.frombuffer(raw, "<i2").astype(np.float32).reshape(-1, reader.getnchannels()).mean(axis=1)/32768
                        if len(pcm) < 32000:
                            break
                        # The timestamp is the beginning of the actual audio window.
                        if stop.wait(max(0, anchor+offset+2-time.time())):
                            return
                        sequence += 1
                        queue.put(sample(source, epoch, sequence, anchor+offset, pcm, media_time_ms=offset*1000))
                        offset += 2
                status(source, "eof")
                return
            import sounddevice as sd
            overflow = [False]

            def receive(indata, frames, timing, flags):
                nonlocal sequence
                if flags:
                    overflow[0] = True
                    return
                sequence += 1
                at = time.time() - (timing.currentTime-timing.inputBufferAdcTime)
                queue.put(sample(source, epoch, sequence, at, indata[:, 0].copy()))

            with sd.InputStream(samplerate=16000, channels=1, dtype="float32", blocksize=32000,
                                device=source.get("device"), callback=receive):
                while not stop.wait(.2):
                    if overflow[0]:
                        raise RuntimeError("audio capture overflow")
        except Exception as exc:
            status(source, type(exc).__name__)
            if source["kind"] == "replay":
                return
        if stop.wait(2):
            return
