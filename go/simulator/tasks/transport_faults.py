"""Bounded, seeded application-level ROS receive and command delay injection."""
from copy import deepcopy
import heapq
import math
import random
import time

DEFAULTS = dict(sensor_latency_ms=0., sensor_jitter_ms=0., sensor_loss=0.,
                command_latency_ms=0., command_jitter_ms=0., command_loss=0.)


def validate(value):
    if not isinstance(value, dict) or set(value) - DEFAULTS.keys():
        raise ValueError("Unknown transport knob")
    out = {**DEFAULTS, **value}
    for key, v in out.items():
        limit = 1 if key.endswith("loss") else 2000
        if type(v) not in (int, float) or not math.isfinite(v) or not 0 <= v <= limit:
            raise ValueError(f"{key} must be finite and between 0 and {limit}")
    return out


class DelayQueue:
    def __init__(self, latency_ms=0, jitter_ms=0, loss=0, seed=0, *, clock=time.monotonic, limit=256):
        self.latency, self.jitter, self.loss = latency_ms/1000, jitter_ms/1000, loss
        self.rng, self.clock, self.limit = random.Random(seed), clock, limit
        self.pending = []
        self.sequence = 0
        self.last_due = 0.
        self.stats = dict(submitted=0, delivered=0, dropped=0, overflow=0,
                          max_pending=0, max_delay_s=0.)

    def submit(self, callback, value):
        now = self.clock()
        self.stats["submitted"] += 1
        if self.rng.random() < self.loss:
            self.stats["dropped"] += 1
            return
        if len(self.pending) >= self.limit:
            self.stats["overflow"] += 1
            return
        # Preserve per-topic order, as an ordered ROS writer would.
        due = max(self.last_due, now + max(0., self.latency + self.rng.uniform(-self.jitter, self.jitter)))
        self.last_due = due
        self.sequence += 1
        heapq.heappush(self.pending, (due, self.sequence, now, callback, deepcopy(value)))
        self.stats["max_pending"] = max(self.stats["max_pending"], len(self.pending))

    def flush(self):
        now = self.clock()
        while self.pending and self.pending[0][0] <= now:
            _, _, sent, callback, value = heapq.heappop(self.pending)
            self.stats["delivered"] += 1
            self.stats["max_delay_s"] = max(self.stats["max_delay_s"], now-sent)
            callback(value)

    def clear(self):
        self.pending.clear()
        self.last_due = 0.


class CommandTransport:
    def __init__(self, drive, knobs, seed, speed_scale=1., *, clock=time.monotonic, leased_drive=None):
        self.drive, self.clock, self.speed_scale = drive, clock, speed_scale
        self.leased_drive = leased_drive
        self.revoked = False
        self.queue = DelayQueue(knobs["command_latency_ms"], knobs["command_jitter_ms"],
                                knobs["command_loss"], seed, clock=clock, limit=64)
        self.queue.stats.update(expired=0, motion_delivered=0, stops_delivered=0)

    def send(self, vx, vy, wz, *, expires_at=None):
        if vx == vy == wz == 0:
            # Local Stop and lease barriers must never wait behind network traffic.
            self.queue.clear()
            self.drive(0., 0., 0.)
            self.queue.stats["stops_delivered"] += 1
            return
        if self.revoked:
            raise ValueError("Command transport authority expired")
        deadline = self.clock() + .5
        if expires_at is not None:
            deadline = min(deadline, expires_at)
        self.queue.submit(self.deliver, (deadline, (vx, vy, wz)))
        self.queue.flush()

    def deliver(self, value):
        deadline, velocity = value
        if self.clock() >= deadline:
            self.revoked = True
            self.queue.stats["expired"] += 1
            self.send(0., 0., 0.)
            raise ValueError("Delayed command expired before delivery")
        scaled = tuple(v*self.speed_scale for v in velocity)
        if self.leased_drive is not None:
            self.leased_drive(*scaled, expires_at=deadline)
        else:
            self.drive(*scaled)
        self.queue.stats["motion_delivered"] += 1

    def tick(self):
        self.queue.flush()


class ReportingPipe:
    def __init__(self, pipe, sensors):
        self.pipe, self.sensors = pipe, sensors

    def send(self, value):
        if isinstance(value, dict):
            value = {**value, "sensor_transport": [dict(q.stats) for q in self.sensors.transport_queues]}
            if hasattr(self.sensors, "diagnostics"):
                value["sensor_diagnostics"] = self.sensors.diagnostics.report()
        self.pipe.send(value)

    def __getattr__(self, name):
        return getattr(self.pipe, name)
