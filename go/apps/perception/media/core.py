"""Temporal measurements and queues. No model downloads or device access."""

from collections import OrderedDict
from dataclasses import dataclass, field
import hashlib
import io
import json
import threading
import time
import uuid
import wave

import cv2
import numpy as np


@dataclass
class Sample:
    source: str
    entity: str
    origin: str
    epoch: str
    sequence: int
    at: float
    payload: object
    clock_error_ms: float | None = None
    inputs: list = field(default_factory=list)
    media_time_ms: float | None = None
    dropped: int = 0


class Latest:
    """One waiting sample per source, with fair oldest-source scheduling."""

    def __init__(self, capacity=8):
        self.capacity = capacity
        self.items = OrderedDict()
        self.condition = threading.Condition()
        self.dropped = 0
        self.closed = False

    def put(self, sample):
        with self.condition:
            if self.closed:
                return
            previous = self.items.get(sample.source)
            if previous is not None:
                sample.dropped += previous.dropped + 1
                self.dropped += 1
            elif len(self.items) >= self.capacity:
                self.items.popitem(last=False)
                self.dropped += 1
            self.items[sample.source] = sample
            self.condition.notify()

    def get(self, timeout=1):
        with self.condition:
            self.condition.wait_for(lambda: self.items or self.closed, timeout)
            return self.items.popitem(last=False)[1] if self.items else None

    def close(self):
        with self.condition:
            self.closed = True
            self.condition.notify_all()


class Changes:
    """Compare a fixed reference and the previous frame at a bounded size.

    A persistent new object stays different from the reference. An input gap
    resets the comparison and reports unknown instead of bridging the gap.
    These are pixel measurements, not semantic claims of an empty/safe room.
    """

    def __init__(self):
        self.reference = self.previous = None
        self.epoch = None
        self.at = 0

    def update(self, sample):
        gray = cv2.cvtColor(cv2.resize(sample.payload, (160, 90)), cv2.COLOR_BGR2GRAY).astype(np.float32)
        reset = (self.reference is None or sample.epoch != self.epoch or sample.at <= self.at
                 or sample.at - self.at > 5)
        self.epoch, self.at = sample.epoch, sample.at
        if reset:
            self.reference = gray.copy()
            self.previous = gray
            return {"comparison": "unknown", "reference_change": None, "motion": None}

        def fraction(reference):
            delta = gray - reference
            delta -= np.median(delta)
            return float(np.mean(np.abs(delta) > 18))

        result = {"comparison": "observed", "reference_change": fraction(self.reference),
                  "motion": fraction(self.previous)}
        self.previous = gray
        return result


def overlap(a, b):
    left, top = max(a[0], b[0]), max(a[1], b[1])
    right, bottom = min(a[2], b[2]), min(a[3], b[3])
    intersection = max(0, right-left) * max(0, bottom-top)
    union = (a[2]-a[0])*(a[3]-a[1]) + (b[2]-b[0])*(b[3]-b[1]) - intersection
    return intersection / union if union > 0 else 0


class Tracks:
    """Per-camera object continuity. IDs never assert a person's identity."""

    def __init__(self):
        self.items = {}
        self.next_id = 0
        self.epoch = None
        self.at = 0

    def update(self, detections, sample):
        if sample.epoch != self.epoch or sample.at <= self.at or sample.at - self.at > 5:
            self.items.clear()
        self.epoch, self.at = sample.epoch, sample.at
        remaining = {key: item for key, item in self.items.items() if sample.at - item["last_at"] <= 3}
        output = []
        for detection in sorted(detections, key=lambda x: -x["score"])[:24]:
            candidates = [(overlap(detection["box"], item["box"]), key) for key, item in remaining.items()
                          if detection["label"] == item["label"]]
            score, key = max(candidates, default=(0, 0))
            if score >= 0.3:
                old = remaining.pop(key)
                first = old["first_at"]
            else:
                self.next_id += 1
                key, first = self.next_id, sample.at
            item = dict(detection, track=key, first_at=first, last_at=sample.at)
            self.items[key] = item
            output.append(item)
        self.items = {key: item for key, item in self.items.items() if sample.at - item["last_at"] <= 3}
        return output


def audio_features(pcm):
    pcm = np.asarray(pcm, dtype=np.float32)
    if not len(pcm) or not np.isfinite(pcm).all():
        raise ValueError("audio contains no finite samples")
    rms = float(np.sqrt(np.mean(np.square(pcm))))
    clipping = float(np.mean(np.abs(pcm) >= 0.999))
    return {"level_dbfs": max(-120., 20 * float(np.log10(max(rms, 1e-6)))),
            "clipping": clipping, "quality": "degraded" if clipping > 0.01 else "good"}


def wav_bytes(pcm, rate=16000):
    output = io.BytesIO()
    with wave.open(output, "wb") as writer:
        writer.setnchannels(1)
        writer.setsampwidth(2)
        writer.setframerate(rate)
        writer.writeframes((np.clip(pcm, -1, 1)*32767).astype("<i2").tobytes())
    return output.getvalue()


class SpeechBuffer:
    """Keep contiguous utterances with pre-roll, capped at ten seconds.

    A gap or a duration limit emits an explicitly partial utterance. A silent
    window ends an utterance, while quiet audio alone never requests ASR.
    """

    def __init__(self):
        self.pending = []
        self.previous = None

    def finish(self, partial=False):
        if not self.pending:
            return None
        first = self.pending[0][0]
        pcm = np.concatenate([entry[0].payload for entry in self.pending])
        refs = [entry[1] for entry in self.pending]
        item = Sample(first.source, first.entity, first.origin, first.epoch, first.sequence,
                      first.at, (pcm, refs, partial), first.clock_error_ms, [], first.media_time_ms)
        self.pending = []
        return item

    def update(self, item, ref, has_speech):
        output = []
        previous = self.previous
        gap = previous and (item.epoch != previous[0].epoch or item.sequence != previous[0].sequence+1
                            or abs(item.at-previous[0].at-len(previous[0].payload)/16000) > .25)
        if gap:
            ended = self.finish(True)
            if ended:
                output.append(ended)
            previous = None
        if has_speech or self.pending:
            if not self.pending and previous:
                # At most 300 ms of pre-roll, using that window's retained bytes.
                old = previous[0]
                prefix = Sample(old.source, old.entity, old.origin, old.epoch, old.sequence,
                                old.at+(len(old.payload)-4800)/16000, old.payload[-4800:], old.clock_error_ms,
                                [], old.media_time_ms+(len(old.payload)-4800)/16 if old.media_time_ms is not None else None)
                self.pending.append((prefix, previous[1]))
            self.pending.append((item, ref))
            limit = sum(len(entry[0].payload) for entry in self.pending) >= 128000
            if not has_speech or limit:
                output.append(self.finish(limit and has_speech))
                # No repeated context after a forced split of ongoing speech.
                previous = None
                self.previous = None
                return output
        self.previous = (item, ref)
        return output

    def expire(self, now):
        if self.pending:
            last = self.pending[-1][0]
            if now > last.at+len(last.payload)/16000+3:
                self.previous = None
                return self.finish(True)
        return None


def keyframe(image):
    scale = min(1., 640 / max(image.shape[:2]))
    resized = cv2.resize(image, (round(image.shape[1]*scale), round(image.shape[0]*scale)))
    for quality in (85, 65, 45):
        ok, encoded = cv2.imencode(".jpg", resized, [cv2.IMWRITE_JPEG_QUALITY, quality])
        if ok and len(encoded) <= 96 << 10:
            # Every model sees the same decoded evidence bytes.
            payload = encoded.tobytes()
            return payload, cv2.imdecode(encoded, cv2.IMREAD_COLOR)
    raise ValueError("keyframe exceeds evidence budget")


def observation(sample, prop, value, model, version, evidence, *, quality="good", unit="", ttl=5000, uncertain=False):
    if isinstance(value, bool):
        typed = {"bool": value}
    elif isinstance(value, (int, float)):
        typed = {"number": value}
    else:
        typed = {"text": str(value)[:8000]}
    origin = sample.origin if sample.origin in ("simulated", "replayed") else "inferred"
    identity = f"{sample.source}/{sample.epoch}/{sample.sequence}/{prop}/{model}/{version}"
    from datetime import datetime, timezone
    record = {"version": 1, "id": hashlib.sha256(identity.encode()).hexdigest(),
              "source": sample.source, "entity": sample.entity, "property": prop, "origin": origin,
              "value": typed, "at": datetime.fromtimestamp(sample.at, timezone.utc).isoformat(),
              "clock_domain": "media:" + sample.epoch, "epoch": sample.epoch, "sequence": sample.sequence,
              "valid_for_ms": ttl, "quality": quality, "unit": unit,
              "model": model, "model_version": version,
              "evidence": [dict(ref, origin=sample.origin) for ref in evidence + sample.inputs]}
    if uncertain:
        record["uncertain"] = True
    if sample.clock_error_ms is not None:
        record["clock_error_ms"] = sample.clock_error_ms
    if sample.media_time_ms is not None:
        record["media_time_ms"] = sample.media_time_ms
    return record
