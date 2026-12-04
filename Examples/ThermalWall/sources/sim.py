"""Simulated source: thermal sensors with slowly moving warm spots.

For showing the wall on a laptop, with no board and no ROS 2. Each reading
is built the way the agent publishes a real grid (signed 16-bit pixels,
degrees Celsius times 50, encoding 16SC1) and goes through the same decode
table as live data. One sensor periodically heats up to the hot peak, well
past what the others reach, so a rule has something to fire on.
"""

from __future__ import annotations

import math
import random
import struct
import threading
import time

from . import MODE_SIM

ENCODING = "16SC1"
UNITS_PER_CELSIUS = 50  # what 16SC1 means in decode.DECODE_TABLE


def frame_celsius(index, elapsed, width, height, hot, noise, cfg):
    """One simulated grid as a flat row-major list of degrees Celsius."""
    ambient = cfg["ambient"] + 1.5 * math.sin(elapsed / 37.0 + index * 1.7)
    # Two warm spots drifting on slow, sensor-specific paths. Together they
    # add at most 6 degrees, so an ordinary sensor stays below ambient + 8
    # and only the hot spell goes beyond that.
    spots = [
        (
            width * (0.5 + 0.36 * math.sin(elapsed / 11.0 + index * 2.1)),
            height * (0.5 + 0.34 * math.cos(elapsed / 13.0 + index * 1.3)),
            3.5,
            5.0,
        ),
        (
            width * (0.5 + 0.38 * math.cos(elapsed / 17.0 + index * 0.9)),
            height * (0.5 + 0.30 * math.sin(elapsed / 7.0 + index * 2.9)),
            2.5,
            3.5,
        ),
    ]
    if hot:
        phase = (elapsed - cfg["hot_delay"]) % cfg["hot_period"]
        if elapsed >= cfg["hot_delay"] and phase < cfg["hot_duration"]:
            envelope = math.sin(math.pi * phase / cfg["hot_duration"]) ** 2
            rise = (cfg["hot_peak"] - cfg["ambient"]) * envelope
            spots.append(
                (
                    width * (0.5 + 0.18 * math.sin(elapsed / 9.0)),
                    height * (0.5 + 0.16 * math.cos(elapsed / 8.0)),
                    rise,
                    3.2,
                )
            )
    values = []
    for y in range(height):
        for x in range(width):
            celsius = ambient + noise.uniform(-0.12, 0.12)
            for cx, cy, amplitude, sigma in spots:
                distance2 = (x - cx) ** 2 + (y - cy) ** 2
                celsius += amplitude * math.exp(-distance2 / (2.0 * sigma * sigma))
            values.append(celsius)
    return values


def encode_frame(values) -> bytes:
    """Pack degrees Celsius the way the agent does: little-endian int16, times 50."""
    return struct.pack(f"<{len(values)}h", *(int(round(v * UNITS_PER_CELSIUS)) for v in values))


def topic_for(index: int) -> str:
    """Simulated sensors are named like a paired board's channel."""
    return f"/sensorlink/sim_{index + 1}/thermal"


class SimSource:
    mode = MODE_SIM
    error = None

    def __init__(
        self,
        hub,
        count: int = 6,
        rate_hz: float = 4.0,
        width: int = 32,
        height: int = 24,
        ambient: float = 21.0,
        hot_peak: float = 37.0,
        hot_period: float = 40.0,
        hot_duration: float = 16.0,
        hot_delay: float = 4.0,
    ):
        self._hub = hub
        self._count = max(1, int(count))
        self._interval = 1.0 / max(0.5, float(rate_hz))
        self._width = int(width)
        self._height = int(height)
        self._cfg = {
            "ambient": float(ambient),
            "hot_peak": float(hot_peak),
            "hot_period": float(hot_period),
            "hot_duration": float(hot_duration),
            "hot_delay": float(hot_delay),
        }
        self._hot_index = self._count // 2
        self._noise = random.Random(7)
        self._stop = threading.Event()
        self._thread = None

    def start(self) -> None:
        for index in range(self._count):
            self._hub.announce(topic_for(index))
        self._thread = threading.Thread(target=self._run, name="sim-source", daemon=True)
        self._thread.start()

    def stop(self) -> None:
        self._stop.set()
        if self._thread is not None:
            self._thread.join(timeout=2.0)

    def publish_once(self, elapsed: float) -> None:
        for index in range(self._count):
            values = frame_celsius(
                index, elapsed, self._width, self._height, index == self._hot_index, self._noise, self._cfg
            )
            self._hub.ingest_image(
                topic_for(index), ENCODING, self._width, self._height, self._width * 2, False, encode_frame(values)
            )

    def _run(self) -> None:
        started = time.monotonic()
        while not self._stop.is_set():
            self.publish_once(time.monotonic() - started)
            self._stop.wait(self._interval)
