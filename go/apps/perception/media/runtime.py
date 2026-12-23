"""Independent bounded workers publish observations through the durable API."""

import argparse
from collections import Counter
import hashlib
import json
import logging
import os
import signal
import threading
import time
import urllib.error
import urllib.request
import uuid

from . import capture, models
from .core import Changes, Latest, Sample, SpeechBuffer, Tracks, audio_features, keyframe, observation, wav_bytes

log = logging.getLogger("perception.media")


class Client:
    def __init__(self, base):
        self.base = base.rstrip("/")
        self.token = os.environ.get("PERCEPTION_API_TOKEN", "")

    def call(self, path, value, content_type="application/json", method="POST"):
        payload = value if isinstance(value, bytes) else json.dumps(value, allow_nan=False).encode()
        headers = {"Content-Type": content_type}
        if self.token:
            headers["Authorization"] = "Bearer " + self.token
        # Identical bytes/ID on retry. A timed-out acknowledgement is ambiguous.
        for attempt in range(3):
            try:
                request = urllib.request.Request(self.base+path, data=payload, headers=headers, method=method)
                with urllib.request.urlopen(request, timeout=7) as reply:
                    return json.loads(reply.read(1 << 20))
            except urllib.error.HTTPError as exc:
                if exc.code < 500 or attempt == 2:
                    raise
            except (OSError, TimeoutError):
                if attempt == 2:
                    raise
            time.sleep(.2*(attempt+1))

    def evidence(self, kind, payload):
        reply = self.call("/v1/evidence/"+kind, payload, "image/jpeg" if kind == "frames" else "audio/wav")
        ref = reply["evidence"]
        if not ref["retained"] or ref["sha256"] != hashlib.sha256(payload).hexdigest():
            raise RuntimeError("evidence acknowledgement does not match model input")
        return ref

    def emit(self, sample, prop, value, model, version, refs, **kw):
        record = observation(sample, prop, value, model, version, refs, **kw)
        self.call("/v1/observations", record)
        return record

    def available(self, sample, available, refs=()):
        record = observation(sample, "capture_available", available, "capture", "1", list(refs),
                             quality="good" if available else "unavailable")
        record["origin"] = sample.origin
        self.call("/v1/observations", record)


class Runtime:
    def __init__(self, config, client):
        self.config, self.client = config, client
        self.stop = threading.Event()
        self.video, self.audio, self.describe = Latest(8), Latest(4), Latest(8)
        self.transcribe = Latest(4)
        self.stats = Counter()
        self.lock = threading.Lock()
        self.workers = []
        self.epoch = uuid.uuid4().hex
        self.phase = "starting"

    def count(self, name, amount=1):
        with self.lock:
            self.stats[name] += amount

    def report(self):
        with self.lock:
            counts = dict(self.stats)
        for name, queue in (("video", self.video), ("audio", self.audio), ("utterances", self.transcribe), ("descriptions", self.describe)):
            with queue.condition:
                counts[name+"_pending"] = len(queue.items)
                counts[name+"_dropped"] = queue.dropped
        log.info("media statistics %s", json.dumps(counts, sort_keys=True))
        try:
            self.client.call("/v1/media", {"epoch": self.epoch, "state": self.phase, "statistics": counts})
        except Exception as exc:
            log.warning("media heartbeat failed: %s", type(exc).__name__)

    def monitor(self):
        self.report()
        while not self.stop.wait(10):
            self.report()

    def status(self, source, status):
        self.count("capture_"+status)
        log.warning("source %s capture status %s", source["id"], status)
        item = capture.sample(source, uuid.uuid4().hex, 1, time.time(), None)
        try:
            self.client.available(item, False)
        except Exception as exc:
            log.warning("capture status recording failed: %s", type(exc).__name__)

    def thread(self, target, *args):
        def guarded():
            try:
                target(*args)
            except Exception as exc:
                log.exception("media worker failed: %s", type(exc).__name__)
                self.count("worker_failures")
                self.stop.set()
        thread = threading.Thread(target=guarded, daemon=True)
        self.workers.append(thread)
        thread.start()

    def visions(self, ready):
        detector = models.Detector(self.config.get("accelerator", "auto"))
        changes, tracks, last_description = {}, {}, {}
        ready.set()
        while not self.stop.is_set():
            item = self.video.get()
            if item is None:
                continue
            started = time.monotonic()
            try:
                payload, item.payload = keyframe(item.payload)
                refs = [self.client.evidence("frames", payload)]
                self.client.available(item, True, refs)
                diff = changes.setdefault(item.source, Changes()).update(item)
                detections = detector(item.payload)
                objects = tracks.setdefault(item.source, Tracks()).update(detections, item)
                counts = dict(sorted(Counter(obj["label"] for obj in objects).items()))
                self.client.emit(item, "objects", json.dumps(objects, separators=(",", ":")), "yolov8n", models.YOLO["revision"], refs)
                self.client.emit(item, "object_counts", json.dumps(counts, separators=(",", ":")), "yolov8n", models.YOLO["revision"], refs)
                for prop in ("reference_change", "motion"):
                    if diff[prop] is not None:
                        self.client.emit(item, prop, diff[prop], "pixel-difference", "1", refs)
                self.client.emit(item, "comparison", diff["comparison"], "pixel-difference", "1", refs)
                self.client.emit(item, "frames_skipped", item.dropped, "capture", "1", refs)
                # The durable attention service decides which scene deserves
                # interpretation; this ceiling bounds expensive descriptions.
                channel = {"source": item.source, "entity": item.entity, "property": "object_counts",
                           "origin": "replayed" if item.origin == "replayed" else "inferred"}
                if time.monotonic() - last_description.get(item.source, 0) >= self.config["describe_every_seconds"]:
                    job = self.client.call("/v1/attention/claim", {"lease_ms": 300000, "channel": channel})["job"]
                    if job:
                        task = Sample(item.source, item.entity, item.origin, item.epoch, item.sequence, item.at,
                                      (payload, refs, job), item.clock_error_ms, item.inputs, item.media_time_ms, item.dropped)
                        self.describe.put(task)
                        last_description[item.source] = time.monotonic()
                self.count("video_samples")
                self.count("video_"+detector.engine+"_samples")
            except models.AcceleratorPending:
                self.count("accelerator_warmup_samples")
            except Exception as exc:
                log.warning("source %s vision failed: %s", item.source, type(exc).__name__)
                self.count("video_errors")
            self.count("video_seconds", time.monotonic()-started)
        detector.close()

    def sounds(self, ready):
        sound = models.Sound()
        buffers = {}
        ready.set()
        while not self.stop.is_set():
            item = self.audio.get()
            if item is None:
                for buffer in buffers.values():
                    ended = buffer.expire(time.time())
                    if ended:
                        self.transcribe.put(ended)
                continue
            started = time.monotonic()
            try:
                refs = [self.client.evidence("audio", wav_bytes(item.payload))]
                self.client.available(item, True, refs)
                features = audio_features(item.payload)
                self.client.emit(item, "level", features["level_dbfs"], "audio-rms", "1", refs, unit="dBFS", quality=features["quality"])
                self.client.emit(item, "clipping", features["clipping"], "audio-rms", "1", refs, quality=features["quality"])
                # Environmental sound is processed independently of speech VAD.
                tags = sound(item.payload)
                self.client.emit(item, "sound", json.dumps(tags, separators=(",", ":")), models.SOUND[0], models.SOUND[1], refs, quality=features["quality"])
                speech = self.speech_timestamps(item.payload, min_speech_duration_ms=250) if features["quality"] == "good" else []
                self.client.emit(item, "speech_present", bool(speech), "silero-vad-v6", "faster-whisper-1.2.1", refs, quality=features["quality"])
                for utterance in buffers.setdefault(item.source, SpeechBuffer()).update(item, refs[0], bool(speech)):
                    self.transcribe.put(utterance)
                self.client.emit(item, "audio_windows_skipped", item.dropped, "capture", "1", refs)
                self.count("audio_samples")
            except Exception as exc:
                log.warning("source %s audio failed: %s", item.source, type(exc).__name__)
                self.count("audio_errors")
            self.count("audio_seconds", time.monotonic()-started)

    def transcriptions(self):
        model = models.Speech()
        while not self.stop.is_set():
            item = self.transcribe.get()
            if item is None:
                continue
            pcm, refs, partial = item.payload
            started = time.monotonic()
            try:
                parts = model(pcm)
                result = {"segments": parts, "partial": partial, "windows_skipped": item.dropped}
                self.client.emit(item, "transcript", json.dumps(result, separators=(",", ":")), models.SPEECH[0], models.SPEECH[1], refs, ttl=30000)
                self.count("transcripts")
            except Exception as exc:
                log.warning("source %s transcription failed: %s", item.source, type(exc).__name__)
                self.count("transcription_errors")
            self.count("transcription_seconds", time.monotonic()-started)

    def descriptions(self):
        model = models.Vision()
        previous = {}
        while not self.stop.is_set():
            item = self.describe.get()
            if item is None:
                continue
            payload, refs, job = item.payload
            before = previous.get(item.source)
            if before and (before[0] != item.epoch or item.at-before[1] > 300):
                before = None
            started = time.monotonic()
            try:
                identical = before is not None and payload == before[2]
                description = "The retained images contain identical bytes." if identical else model(payload, before[2] if before else None)
                evidence = refs + (before[3] if before else [])
                self.client.emit(item, "description", description, "image-equality" if identical else models.VISION[0],
                                 "1" if identical else models.VISION[1]+"/single512-v1", evidence, ttl=60000, uncertain=not identical)
                previous[item.source] = (item.epoch, item.at, payload, refs)
                # A newer observation can supersede this lease during inference.
                try:
                    self.client.call("/v1/attention/complete", {"channel": job["channel"], "lease": job["lease"]})
                except urllib.error.HTTPError as exc:
                    if exc.code != 409:
                        raise
                    self.count("description_superseded")
                self.count("descriptions")
            except Exception as exc:
                log.warning("source %s description failed: %s", item.source, type(exc).__name__)
                self.count("description_errors")
            self.count("description_seconds", time.monotonic()-started)

    def run(self):
        self.thread(self.monitor)
        if self.config["audio"]:
            # faster_whisper imports its vad submodule during package import.
            # Import it once before either worker starts, avoiding Python's
            # circular module-lock failure under concurrent first imports.
            from faster_whisper.vad import get_speech_timestamps
            self.speech_timestamps = get_speech_timestamps
        cv_ready, audio_ready = threading.Event(), threading.Event()
        if self.config["video"]:
            self.thread(self.visions, cv_ready)
            self.thread(self.descriptions)
        else:
            cv_ready.set()
        if self.config["audio"]:
            self.thread(self.sounds, audio_ready)
            self.thread(self.transcriptions)
        else:
            audio_ready.set()
        while not self.stop.wait(.2):
            if cv_ready.is_set() and audio_ready.is_set():
                break
        if not self.stop.is_set():
            self.phase = "running"
            for source in self.config["video"]:
                self.thread(capture.video, source, self.video, self.stop, self.status)
            for source in self.config["audio"]:
                self.thread(capture.audio, source, self.audio, self.stop, self.status)
        self.stop.wait()
        for queue in (self.video, self.audio, self.describe, self.transcribe):
            queue.close()
        deadline = time.monotonic()+8
        for thread in self.workers:
            thread.join(max(0, deadline-time.monotonic()))
        self.phase = "failed" if self.stats["worker_failures"] else "stopped"
        self.report()
        return 1 if self.stats["worker_failures"] else 0


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--config", required=True)
    parser.add_argument("--api", default="http://127.0.0.1:8098")
    args = parser.parse_args()
    logging.basicConfig(level=logging.INFO, format="%(asctime)s %(name)s %(message)s")
    config = capture.load_config(args.config)
    if not config["video"] and not config["audio"]:
        log.info("no media sources configured")
        return
    runtime = Runtime(config, Client(args.api))
    signal.signal(signal.SIGTERM, lambda *_: runtime.stop.set())
    signal.signal(signal.SIGINT, lambda *_: runtime.stop.set())
    raise SystemExit(runtime.run())


if __name__ == "__main__":
    main()
