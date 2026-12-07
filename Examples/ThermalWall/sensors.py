"""Per-sensor state: the latest grid of every thermal sensor on the wall.

A sensor is one ROS 2 topic. Sources (sources/ros2.py, sources/sim.py) push
readings in; the rule engine and the dashboard read snapshots out. Nothing
here knows how many sensors there are or what they are called.
"""

from __future__ import annotations

import math
import re
import threading
import time

import decode

# What a scalar sensor_msgs/msg/Temperature reading reports as its format.
SCALAR_ENCODING = "temperature"

STATUS_WAITING = "waiting"  # topic seen, no reading yet
STATUS_OK = "ok"
STATUS_UNSUPPORTED = "unsupported"  # an encoding outside the decode table
STATUS_MALFORMED = "malformed"  # a reading whose sizes do not add up


def default_name(topic: str) -> str:
    """The display name a sensor has until the user gives it one.

    A topic of three parts is read as /<root>/<source>/<channel> and shown as
    "<source> · <channel>": the agent names a paired board's channel
    /sensorlink/<source>/<channel> (topicFor in
    go/internal/agent/ros2sensor/message.go), and the root says nothing a
    viewer needs. The rule goes by the shape of the topic, not by its root,
    so no topic name is written here. Any other topic keeps its path. Only
    the display name uses this; discovery goes by message type.
    """
    parts = [part for part in topic.split("/") if part]
    if len(parts) == 3:
        return f"{parts[1]} · {parts[2]}"
    return topic.lstrip("/")


def wall_order(topic: str):
    """Sort key that puts sensor 2 before sensor 10."""
    return [int(part) if part.isdigit() else part for part in re.split(r"(\d+)", topic)]


def sensor_group(topic: str) -> str:
    """The topic path without its last part: the topics of one sensor share it."""
    return topic.rsplit("/", 1)[0]


class Sensor:
    """The latest state of one topic."""

    def __init__(self, topic: str, now: float):
        self.id = topic
        self.status = STATUS_WAITING
        self.encoding = ""
        self.width = 0
        self.height = 0
        self.values = None  # flat row-major list of degrees Celsius, or None
        self.stats = None  # decode.grid_stats result, or None
        self.detail = ""
        self.first_seen = now
        self.last_frame = None

    def age(self, now: float) -> float:
        """Seconds since the last reading, or since the topic appeared."""
        return max(0.0, now - (self.last_frame if self.last_frame is not None else self.first_seen))


class SensorView:
    """An immutable snapshot of one sensor at one moment."""

    __slots__ = ("id", "status", "encoding", "width", "height", "values", "stats", "detail", "age", "stale", "frame_time")

    def __init__(self, sensor: Sensor, now: float, stale_after: float):
        self.id = sensor.id
        self.status = sensor.status
        self.encoding = sensor.encoding
        self.width = sensor.width
        self.height = sensor.height
        self.values = sensor.values
        self.stats = sensor.stats
        self.detail = sensor.detail
        self.age = sensor.age(now)
        self.frame_time = sensor.last_frame  # on the hub's clock; None before the first reading
        self.stale = self.age > stale_after

    @property
    def usable(self) -> bool:
        """True when a rule may judge this sensor: fresh, decoded numbers."""
        return self.status == STATUS_OK and not self.stale and self.stats is not None


class SensorHub:
    """Thread-safe store of every sensor the source currently reports."""

    def __init__(self, stale_after: float, clock=time.monotonic):
        self.stale_after = float(stale_after)
        self._clock = clock
        self._lock = threading.Lock()
        self._sensors = {}

    def _sensor(self, topic: str, now: float) -> Sensor:
        sensor = self._sensors.get(topic)
        if sensor is None:
            sensor = self._sensors[topic] = Sensor(topic, now)
        return sensor

    def announce(self, topic: str) -> None:
        """A topic exists; it may not have delivered a reading yet."""
        with self._lock:
            self._sensor(topic, self._clock())

    def remove(self, topic: str) -> None:
        with self._lock:
            self._sensors.pop(topic, None)

    def retain(self, topics) -> None:
        """Drop every sensor whose topic is not in `topics`."""
        keep = set(topics)
        with self._lock:
            for topic in [t for t in self._sensors if t not in keep]:
                del self._sensors[topic]

    def ingest_image(self, topic, encoding, width, height, step, is_bigendian, data) -> None:
        """One image reading. The decode table decides what it means."""
        now = self._clock()
        try:
            values = decode.decode_image(encoding, width, height, step, is_bigendian, data)
        except decode.UnsupportedEncoding as exc:
            self._set_unreadable(topic, now, STATUS_UNSUPPORTED, encoding, str(exc))
            return
        except decode.MalformedFrame as exc:
            self._set_unreadable(topic, now, STATUS_MALFORMED, encoding, f"malformed frame: {exc}")
            return
        self._set_grid(topic, now, encoding, int(width), int(height), values)

    def ingest_scalar(self, topic, celsius) -> None:
        """One scalar temperature in degrees Celsius: a grid of one value."""
        celsius = float(celsius)
        value = celsius if math.isfinite(celsius) else None
        self._set_grid(topic, self._clock(), SCALAR_ENCODING, 1, 1, [value])

    def _set_grid(self, topic, now, encoding, width, height, values) -> None:
        stats = decode.grid_stats(values, width)
        with self._lock:
            sensor = self._sensor(topic, now)
            sensor.status = STATUS_OK
            sensor.encoding = encoding
            sensor.width = width
            sensor.height = height
            sensor.values = values
            sensor.stats = stats
            sensor.detail = "" if stats is not None else "the reading holds no finite value"
            sensor.last_frame = now

    def _set_unreadable(self, topic, now, status, encoding, detail) -> None:
        with self._lock:
            sensor = self._sensor(topic, now)
            sensor.status = status
            sensor.encoding = encoding
            sensor.width = sensor.height = 0
            sensor.values = None
            sensor.stats = None
            sensor.detail = detail
            sensor.last_frame = now

    def snapshot(self):
        """Every sensor the wall shows, ordered by topic (numbers by value).

        A picture topic (a rendered preview) is left out when the same sensor
        also has a topic that is not a picture: the temperature topic is the
        sensor's tile. A picture topic on its own stays, as an unsupported
        format, so nothing vanishes without a trace.
        """
        now = self._clock()
        with self._lock:
            views = [SensorView(sensor, now, self.stale_after) for sensor in self._sensors.values()]
        has_reading_topic = set()
        for view in views:
            if not _is_picture_topic(view):
                has_reading_topic.add(sensor_group(view.id))
        shown = [v for v in views if not (_is_picture_topic(v) and sensor_group(v.id) in has_reading_topic)]
        shown.sort(key=lambda view: wall_order(view.id))
        return shown


def _is_picture_topic(view: SensorView) -> bool:
    return view.status == STATUS_UNSUPPORTED and decode.is_picture(view.encoding)
