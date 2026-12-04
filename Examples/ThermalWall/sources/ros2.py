"""Live source: thermal sensors that arrive as ROS 2 topics.

Sensors are found by message type, never by topic name: every topic of type
sensor_msgs/msg/Image or sensor_msgs/msg/Temperature that has a publisher is
a sensor. The graph is read again every few seconds, so a sensor that
appears gets a tile and one whose topic disappears loses it.

The source says what it sees. It logs how it was started (middleware, domain,
discovery scope), and every time the set of topics in the graph changes it
logs each topic with what was done with it and why. The same facts, in
short, are in `graph`, which the dashboard shows when the wall is empty: an
empty wall with no word about why cost a debugging round on a device.

rclpy is imported only inside Ros2Source._run, so this module (and its pure
helpers below) can be imported and tested on a machine without ROS 2.
"""

from __future__ import annotations

import logging
import os
import threading
import time
from dataclasses import dataclass

from . import MODE_ROS2

log = logging.getLogger("thermalwall.ros2")

IMAGE_TYPE = "sensor_msgs/msg/Image"
TEMPERATURE_TYPE = "sensor_msgs/msg/Temperature"
SENSOR_TYPES = (IMAGE_TYPE, TEMPERATURE_TYPE)

NODE_NAME = "thermal_wall"
NODE_NAMESPACE = "/"

REASON_SENSOR = "taken as a sensor"
REASON_NO_PUBLISHER = "a sensor type, but nobody publishes it"
REASON_OTHER_TYPE = "not a sensor type"
REASON_OWN = "only this app's own endpoints"


@dataclass(frozen=True)
class TopicDecision:
    """What the source does with one topic of the graph, and why."""

    topic: str
    types: tuple
    # The sensor type the topic is subscribed with, or None when it is ignored.
    sensor_type: str | None
    reason: str
    # False when nobody but this app publishes or subscribes the topic.
    foreign: bool = True

    @property
    def taken(self) -> bool:
        return self.sensor_type is not None

    def line(self) -> str:
        """One log line for this topic."""
        kind = "sensor " if self.taken else "ignored"
        text = f"{kind} {self.topic} ({', '.join(self.types) or 'no type'})"
        return text if self.taken else f"{text}: {self.reason}"


def classify_topics(names_and_types, publisher_count, foreign_endpoints=None):
    """Decide for every topic of a ROS 2 graph whether it is a sensor.

    names_and_types is what Node.get_topic_names_and_types() returns: pairs
    of a topic name and the list of its type names. publisher_count(topic)
    is Node.count_publishers. A sensor-typed topic nobody publishes is left
    out: this app's own subscription keeps a topic in the graph after its
    publisher has gone, and such a topic is a sensor that disappeared.

    foreign_endpoints(topic) is how many publishers and subscribers of the
    topic are not this app's own; without it every topic counts as someone
    else's. A node always has topics of its own (/rosout, /parameter_events),
    so only the topics of others say that another participant was met.

    Returns a list of TopicDecision, ordered by topic.
    """
    decisions = []
    for name, types in sorted(names_and_types, key=lambda item: item[0]):
        types = tuple(types)
        foreign = True if foreign_endpoints is None else foreign_endpoints(name) > 0
        wanted = next((t for t in SENSOR_TYPES if t in types), None)
        if wanted is None:
            reason = REASON_OTHER_TYPE if foreign else REASON_OWN
            decisions.append(TopicDecision(name, types, None, reason, foreign))
        elif publisher_count(name) <= 0:
            decisions.append(TopicDecision(name, types, None, REASON_NO_PUBLISHER, foreign))
        else:
            decisions.append(TopicDecision(name, types, wanted, REASON_SENSOR, foreign))
    return decisions


def select_topics(names_and_types, publisher_count):
    """The sensor topics of a ROS 2 graph, as {topic: type name}."""
    return {d.topic: d.sensor_type for d in classify_topics(names_and_types, publisher_count) if d.taken}


def graph_counts(decisions) -> dict:
    """How many topics other participants show, and how many are sensors."""
    return {
        "topics": sum(1 for d in decisions if d.foreign),
        "sensors": sum(1 for d in decisions if d.taken),
    }


def graph_report(decisions, settings: dict) -> list:
    """The log lines for one reading of the graph: a summary, then every topic."""
    counts = graph_counts(decisions)
    own = len(decisions) - counts["topics"]
    where = f"domain {settings['domain']}, {settings['middleware']}, {settings['scope']}"
    if counts["topics"] == 0:
        summary = (
            f"ROS 2 graph: no topic from any other participant ({where}), only {own} of this app's own. "
            "Nothing publishes where this app can see it."
        )
    else:
        ignored = counts["topics"] - counts["sensors"]
        summary = (
            f"ROS 2 graph: {counts['topics']} topics from other participants ({where}): "
            f"{counts['sensors']} taken as sensors, {ignored} ignored; this app's own besides: {own}"
        )
    return [summary] + ["  " + d.line() for d in decisions]


def discovery_settings(env) -> dict:
    """What decides whom this app can meet, as the environment states it."""
    localhost_only = env.get("ROS_LOCALHOST_ONLY", "").strip()
    discovery_range = env.get("ROS_AUTOMATIC_DISCOVERY_RANGE", "").strip()
    device_only = localhost_only == "1" or discovery_range.upper() == "LOCALHOST"
    return {
        "middleware": env.get("RMW_IMPLEMENTATION", "").strip() or "the image's default middleware",
        "domain": env.get("ROS_DOMAIN_ID", "").strip() or "0",
        "localhost_only": device_only,
        "scope": "this device only" if device_only else "the device's networks",
        "distro": env.get("ROS_DISTRO", "").strip() or "unknown",
        "ROS_LOCALHOST_ONLY": localhost_only or "not set",
        "ROS_AUTOMATIC_DISCOVERY_RANGE": discovery_range or "not set",
    }


def image_fields(message) -> dict:
    """The fields of a sensor_msgs/msg/Image the decode table needs."""
    return {
        "encoding": str(message.encoding),
        "width": int(message.width),
        "height": int(message.height),
        "step": int(message.step),
        "is_bigendian": bool(message.is_bigendian),
        "data": bytes(message.data),
    }


def temperature_celsius(message) -> float:
    """sensor_msgs/msg/Temperature.temperature is degrees Celsius by definition."""
    return float(message.temperature)


def deliver(hub, topic, type_name, message) -> None:
    """Hand one received message to the sensor hub."""
    if type_name == IMAGE_TYPE:
        hub.ingest_image(topic, **image_fields(message))
    elif type_name == TEMPERATURE_TYPE:
        hub.ingest_scalar(topic, temperature_celsius(message))


def _foreign_endpoints(node, topic) -> int:
    """Publishers and subscribers of a topic that are not this app's node."""
    endpoints = node.get_publishers_info_by_topic(topic) + node.get_subscriptions_info_by_topic(topic)
    return sum(1 for e in endpoints if (e.node_name, e.node_namespace) != (NODE_NAME, NODE_NAMESPACE))


class Ros2Source:
    mode = MODE_ROS2

    def __init__(self, hub, rescan_seconds: float = 3.0, env=None, wall_clock=time.time):
        self._hub = hub
        self._rescan_seconds = float(rescan_seconds)
        self._settings = discovery_settings(os.environ if env is None else env)
        self._wall_clock = wall_clock
        self._stop = threading.Event()
        self._thread = None
        self._lock = threading.Lock()
        self._error = None
        self._graph = {"topics": 0, "sensors": 0, "read_at": None}
        self._reported = None  # the graph as last logged

    @property
    def error(self):
        with self._lock:
            return self._error

    @property
    def graph(self) -> dict:
        """What the last reading of the ROS 2 graph showed.

        topics: topics other participants publish or subscribe; sensors: how
        many of them this app subscribed as sensors; read_at: wall-clock time
        of that reading, None before the first one.
        """
        with self._lock:
            out = dict(self._graph)
        for key in ("domain", "middleware", "localhost_only"):
            out[key] = self._settings[key]
        return out

    def _set_error(self, text) -> None:
        with self._lock:
            self._error = text

    def start(self) -> None:
        self._thread = threading.Thread(target=self._run, name="ros2-source", daemon=True)
        self._thread.start()

    def stop(self) -> None:
        self._stop.set()
        if self._thread is not None:
            self._thread.join(timeout=5.0)

    def _run(self) -> None:
        """The source thread. Whatever ends it is logged with its traceback."""
        s = self._settings
        log.info(
            "ROS 2 source starting: middleware %s, domain %s, discovery %s "
            "(ROS_LOCALHOST_ONLY %s, ROS_AUTOMATIC_DISCOVERY_RANGE %s), distro %s",
            s["middleware"],
            s["domain"],
            s["scope"],
            s["ROS_LOCALHOST_ONLY"],
            s["ROS_AUTOMATIC_DISCOVERY_RANGE"],
            s["distro"],
        )
        try:
            import rclpy
            from rclpy.executors import SingleThreadedExecutor
            from rclpy.qos import qos_profile_sensor_data
            from sensor_msgs.msg import Image, Temperature
        except Exception as exc:  # ImportError, or a broken ROS 2 environment
            self._set_error(
                f"ROS 2 is not available in this process ({type(exc).__name__}: {exc}). "
                "No sensor data is shown. Run the app in its ROS 2 container, "
                "or start it with THERMAL_WALL_SOURCE=sim for simulated sensors."
            )
            log.error(self.error, exc_info=True)
            return

        message_classes = {IMAGE_TYPE: Image, TEMPERATURE_TYPE: Temperature}
        context = None
        try:
            # A context of its own: rclpy then installs no signal handlers,
            # which belong to the main thread and to app.py.
            context = rclpy.Context()
            rclpy.init(context=context)
            node = rclpy.create_node(NODE_NAME, context=context)
            executor = SingleThreadedExecutor(context=context)
            executor.add_node(node)
            log.info("ROS 2 node %s%s is up; the graph is read every %g s", NODE_NAMESPACE, NODE_NAME, self._rescan_seconds)
            subscriptions = {}  # topic -> (type name, subscription)
            next_scan = 0.0
            while not self._stop.is_set():
                now = time.monotonic()
                if now >= next_scan:
                    next_scan = now + self._rescan_seconds
                    self._rescan_guarded(node, subscriptions, message_classes, qos_profile_sensor_data)
                executor.spin_once(timeout_sec=0.1)
            log.info("ROS 2 source stopped on request")
        except Exception as exc:
            self._set_error(f"The ROS 2 source stopped ({type(exc).__name__}: {exc}). No sensor data is shown.")
            log.exception("ROS 2 source stopped")
        finally:
            if context is not None:
                try:
                    rclpy.shutdown(context=context)
                except Exception:
                    log.exception("ROS 2 did not shut down cleanly")

    def _rescan_guarded(self, node, subscriptions, message_classes, qos) -> None:
        """One reading of the graph. A reading that fails is reported and tried again."""
        try:
            self._rescan(node, subscriptions, message_classes, qos)
        except Exception as exc:
            text = f"Reading the ROS 2 graph failed ({type(exc).__name__}: {exc}). Sensors may be missing."
            if text != self.error:  # the same failure every few seconds is logged once
                log.exception("reading the ROS 2 graph failed; trying again in %g s", self._rescan_seconds)
            self._set_error(text)
        else:
            if self.error is not None:
                log.info("reading the ROS 2 graph works again")
                self._set_error(None)

    def _rescan(self, node, subscriptions, message_classes, qos) -> None:
        decisions = classify_topics(
            node.get_topic_names_and_types(),
            node.count_publishers,
            lambda topic: _foreign_endpoints(node, topic),
        )
        wanted = {d.topic: d.sensor_type for d in decisions if d.taken}
        for topic in [t for t in subscriptions if wanted.get(t) != subscriptions[t][0]]:
            node.destroy_subscription(subscriptions.pop(topic)[1])
            self._hub.remove(topic)
            log.info("sensor topic gone: %s", topic)
        for topic, type_name in wanted.items():
            if topic in subscriptions:
                continue
            subscription = node.create_subscription(
                message_classes[type_name], topic, self._callback(topic, type_name), qos
            )
            subscriptions[topic] = (type_name, subscription)
            self._hub.announce(topic)
            log.info("sensor topic found: %s (%s)", topic, type_name)
        self.note_graph(decisions)

    def note_graph(self, decisions) -> None:
        """Record one reading of the graph, and log it when it differs from the last."""
        counts = graph_counts(decisions)
        counts["read_at"] = self._wall_clock()
        with self._lock:
            self._graph = counts
        seen = tuple(decisions)
        if seen != self._reported:
            self._reported = seen
            for line in graph_report(decisions, self._settings):
                log.info("%s", line)

    def _callback(self, topic, type_name):
        def on_message(message):
            try:
                deliver(self._hub, topic, type_name, message)
            except Exception:
                log.exception("could not read a message on %s", topic)

        return on_message
