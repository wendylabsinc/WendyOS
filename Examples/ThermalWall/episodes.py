"""Reading a downloaded Wendy Data episode as a moment on the wall.

An episode directory, as `wendy data download` writes it, holds:

    manifest.json                      who triggered it, when, which sources
    events.jsonl                       application events, with episode_nanos
    ros2/<key>/<key>_0.mcap            the recorded sensor topics
    ros2/<key>-clock_samples.jsonl     wall clock against the episode's clock

Episode time zero is the trigger. Each reading is placed at the time it was
TAKEN (the message's publish time, which the agent moved from the board's
clock onto the device's), not at the time it arrived, and that wall-clock
time becomes seconds from the trigger through the clock samples.
"""

from __future__ import annotations

import json
import math
import os
import re

import cdr
import decode
import mcapfile
import sensors as sensors_module

NANOS = 1_000_000_000
TIMING_SUFFIX = "/timing"  # ros2sensor.TimingTopic in the agent
# An episode whose earliest reading is later than this many seconds before
# the trigger holds nothing from before it.
STARTS_AT_TRIGGER_SECONDS = 0.25
STARTS_AT_TRIGGER_NOTE = "This episode starts at the trigger: the device's agent kept no buffer for these sensors."
EPISODE_NAME = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$")


class ClockMapping:
    """Wall-clock nanoseconds to episode nanoseconds.

    Built from the rows of clock_samples.jsonl, each of which pairs a wall
    time (sample.target_nanos) with the episode time at that instant. Between
    two samples the offset is interpolated; outside them the nearest sample's
    offset holds, which is how a reading from before the first sample (one
    taken before the trigger) is placed.
    """

    def __init__(self, pairs):
        # (wall nanoseconds, episode nanoseconds), by wall time.
        self._pairs = sorted(set(pairs))
        if not self._pairs:
            raise ValueError("no clock samples")

    def __len__(self):
        return len(self._pairs)

    def to_episode_nanos(self, wall_nanos: int) -> int:
        pairs = self._pairs
        if wall_nanos <= pairs[0][0]:
            return wall_nanos + (pairs[0][1] - pairs[0][0])
        if wall_nanos >= pairs[-1][0]:
            return wall_nanos + (pairs[-1][1] - pairs[-1][0])
        low, high = 0, len(pairs) - 1
        while high - low > 1:
            middle = (low + high) // 2
            if pairs[middle][0] <= wall_nanos:
                low = middle
            else:
                high = middle
        (wall_a, episode_a), (wall_b, episode_b) = pairs[low], pairs[high]
        offset_a, offset_b = episode_a - wall_a, episode_b - wall_b
        fraction = (wall_nanos - wall_a) / (wall_b - wall_a)
        return wall_nanos + offset_a + round((offset_b - offset_a) * fraction)

    def to_seconds(self, wall_nanos: int) -> float:
        return self.to_episode_nanos(wall_nanos) / NANOS


def read_clock_samples(path):
    """The (wall, episode) pairs of a clock_samples.jsonl file."""
    pairs = []
    with open(path, "r", encoding="utf-8") as handle:
        for line in handle:
            line = line.strip()
            if not line:
                continue
            try:
                row = json.loads(line)
                pairs.append((int(row["sample"]["target_nanos"]), int(row["episode_nanos"])))
            except (ValueError, KeyError, TypeError):
                continue
    return pairs


class Track:
    """One sensor topic of a moment: its readings in order of when they were taken."""

    def __init__(self, topic, kind):
        self.id = topic
        self.kind = kind  # "image" or "temperature"
        self.times = []  # seconds from the trigger
        self._payloads = []  # raw CDR messages, decoded on demand

    def add(self, seconds, payload):
        self.times.append(seconds)
        self._payloads.append(payload)

    def sort(self):
        order = sorted(range(len(self.times)), key=self.times.__getitem__)
        self.times = [self.times[i] for i in order]
        self._payloads = [self._payloads[i] for i in order]

    def reading(self, index):
        """Decode one reading: (encoding, width, height, values in Celsius).

        Raises decode.UnsupportedEncoding, decode.MalformedFrame or
        cdr.CdrError; the decode table decides, exactly as on the live wall.
        """
        if self.kind == "temperature":
            celsius = cdr.decode_temperature(self._payloads[index])["temperature"]
            return sensors_module.SCALAR_ENCODING, 1, 1, [celsius if math.isfinite(celsius) else None]
        image = cdr.decode_image(self._payloads[index])
        values = decode.decode_image(
            image["encoding"], image["width"], image["height"], image["step"], image["is_bigendian"], image["data"]
        )
        return image["encoding"], image["width"], image["height"], values

    def encoding(self):
        """The first reading's encoding, without decoding its pixels."""
        if self.kind == "temperature" or not self._payloads:
            return sensors_module.SCALAR_ENCODING if self.kind == "temperature" else ""
        try:
            return cdr.decode_image(self._payloads[0])["encoding"]
        except cdr.CdrError:
            return ""


class Episode:
    def __init__(self, directory):
        self.directory = directory
        self.id = os.path.basename(os.path.normpath(directory))
        self.manifest_id = ""
        self.trigger_time = None  # Unix seconds
        self.campaign = ""
        self.trigger_reason = ""
        self.trigger_expression = ""
        self.tracks = {}  # topic -> Track
        self.timing = {}  # topic -> the values of each of its /timing messages
        self.events = []  # {"t", "name", "type", "attributes"}
        self.problems = []  # sentences

    @property
    def problem(self):
        return " ".join(self.problems) or None

    def span(self):
        """(seconds before the trigger, seconds after it) the readings cover."""
        times = [t for track in self.tracks.values() for t in (track.times[:1] + track.times[-1:])]
        if not times:
            return 0.0, 0.0
        return max(0.0, -min(times)), max(0.0, max(times))

    def starts_at_trigger(self):
        times = [track.times[0] for track in self.tracks.values() if track.times]
        return bool(times) and min(times) > -STARTS_AT_TRIGGER_SECONDS

    def trigger_event(self):
        """The event that fired the campaign, when the episode holds it.

        The manifest gives the reason as "event:<name>"; the event of that
        name nearest to time zero is the one.
        """
        name = self.trigger_reason[len("event:") :] if self.trigger_reason.startswith("event:") else None
        candidates = [e for e in self.events if e["type"] == "event" and (name is None or e["name"] == name)]
        candidates = [e for e in candidates if abs(e["t"]) <= 2.0]
        return min(candidates, key=lambda e: abs(e["t"])) if candidates else None

    def trigger_sensor(self):
        event = self.trigger_event()
        sensor_id = event and event["attributes"].get("sensor_id")
        return sensor_id if isinstance(sensor_id, str) else None


def _read_json(path):
    with open(path, "r", encoding="utf-8") as handle:
        return json.load(handle)


def load_episode(directory) -> Episode:
    """Read an episode directory. Trouble with its contents becomes a sentence
    in episode.problems; only a directory that cannot be read at all raises
    OSError."""
    episode = Episode(directory)

    manifest = {}
    try:
        manifest = _read_json(os.path.join(directory, "manifest.json"))
        if not isinstance(manifest, dict):
            raise ValueError("not an object")
    except (OSError, ValueError) as exc:
        manifest = {}
        episode.problems.append(f"manifest.json could not be read ({exc}).")
    trigger = manifest.get("trigger") if isinstance(manifest.get("trigger"), dict) else {}
    episode.manifest_id = str(manifest.get("id") or "")
    episode.campaign = str(trigger.get("campaign_name") or "")
    episode.trigger_reason = str(trigger.get("reason") or "")
    episode.trigger_expression = str(trigger.get("expression") or "")
    started = manifest.get("started_unix_nanos")
    if isinstance(started, int) and started > 0:
        episode.trigger_time = started / NANOS

    events_path = os.path.join(directory, "events.jsonl")
    if os.path.exists(events_path):
        try:
            with open(events_path, "r", encoding="utf-8") as handle:
                for line in handle:
                    try:
                        row = json.loads(line)
                        attributes = row.get("attributes")
                        episode.events.append(
                            {
                                "t": int(row["episode_nanos"]) / NANOS,
                                "type": str(row.get("type") or ""),
                                "name": str(row.get("name") or row.get("model") or ""),
                                "attributes": attributes if isinstance(attributes, dict) else {},
                            }
                        )
                    except (ValueError, KeyError, TypeError, AttributeError):
                        continue
        except OSError as exc:
            episode.problems.append(f"events.jsonl could not be read ({exc}).")
    episode.events.sort(key=lambda e: e["t"])

    bags = []
    ros2 = os.path.join(directory, "ros2")
    if os.path.isdir(ros2):
        for entry in sorted(os.listdir(ros2)):
            folder = os.path.join(ros2, entry)
            if os.path.isdir(folder):
                bags.extend((entry, os.path.join(folder, name)) for name in sorted(os.listdir(folder)) if name.endswith(".mcap"))
    if not bags:
        episode.problems.append("The episode holds no ROS 2 recording.")

    for key, path in bags:
        _read_bag(episode, manifest, key, path)

    for track in episode.tracks.values():
        track.sort()
    if bags and not episode.tracks and not episode.problems:
        episode.problems.append("The recording holds no thermal topics.")
    return episode


def _read_bag(episode, manifest, key, path):
    name = os.path.basename(path)
    try:
        recording = mcapfile.read(path)
    except mcapfile.UnsupportedCompression as exc:
        # Never guessed at: the episode says which compression it could not read.
        episode.problems.append(f"{name}: {exc}.")
        return
    except (mcapfile.McapError, OSError) as exc:
        episode.problems.append(f"{name} could not be read ({exc}).")
        return
    if recording.truncated:
        episode.problems.append(f"{name} ends early; it is shown up to where it stops.")

    wanted = {cdr.IMAGE: "image", cdr.TEMPERATURE: "temperature"}
    if not any(m.channel.schema_name in wanted or m.channel.schema_name == cdr.DIAGNOSTIC_ARRAY for m in recording.messages):
        return

    # The bag's clock samples sit beside its folder, under the same name.
    clock = None
    samples_path = os.path.join(os.path.dirname(os.path.dirname(path)), key + "-clock_samples.jsonl")
    try:
        clock = ClockMapping(read_clock_samples(samples_path))
    except (OSError, ValueError):
        started_unix = manifest.get("started_unix_nanos")
        started_episode = manifest.get("started_episode_nanos", 0)
        if isinstance(started_unix, int) and started_unix > 0 and isinstance(started_episode, int):
            clock = ClockMapping([(started_unix, started_episode)])
            episode.problems.append(
                f"{name} has no clock samples; its readings are placed by the episode's start time, which is less exact."
            )
        else:
            episode.problems.append(f"{name} has no clock samples and cannot be placed on the episode's timeline.")
            return

    for message in recording.messages:
        channel = message.channel
        if channel.message_encoding != "cdr":
            continue
        # Taken, not arrived. A writer that leaves publish time unset has
        # only the arrival to offer.
        taken = message.publish_time or message.log_time
        seconds = clock.to_seconds(taken)
        if channel.schema_name in wanted:
            track = episode.tracks.get(channel.topic)
            if track is None:
                track = episode.tracks[channel.topic] = Track(channel.topic, wanted[channel.schema_name])
            track.add(seconds, message.data)
        elif channel.schema_name == cdr.DIAGNOSTIC_ARRAY and channel.topic.endswith(TIMING_SUFFIX):
            topic = channel.topic[: -len(TIMING_SUFFIX)]
            try:
                statuses = cdr.decode_diagnostic_array(message.data)["status"]
            except cdr.CdrError:
                continue
            if statuses:
                episode.timing.setdefault(topic, []).append(statuses[0]["values"])


def timing_facts(values_list):
    """Summarise a sensor's /timing messages; None when there are none.

    The keys are the agent's (go/internal/agent/ros2sensor/timing.go):
    mapping_method is two_way_echo or one_way_arrival for a reading the board
    stamped; a reading with no board time is stamped on arrival and has no
    mapping_method. timestamp_uncertainty_nanos bounds the whole placement
    when the board said how well it knows its own time.
    """
    if not values_list:
        return None
    counts = {"echo": 0, "arrival_estimate": 0, "arrival": 0}
    worst = {"echo": None, "arrival_estimate": None}
    unbounded = {"echo": False, "arrival_estimate": False}
    for values in values_list:
        method = values.get("mapping_method")
        key = {"two_way_echo": "echo", "one_way_arrival": "arrival_estimate"}.get(method, "arrival")
        counts[key] += 1
        if key == "arrival":
            continue
        bound = values.get("timestamp_uncertainty_nanos", "")
        if bound.isdigit():
            worst[key] = max(worst[key] or 0, int(bound))
        else:
            unbounded[key] = True
            mapping = values.get("mapping_uncertainty_nanos", "")
            if mapping.isdigit():
                worst[key] = max(worst[key] or 0, int(mapping))
    total = len(values_list)

    def milliseconds(nanos):
        return f"{nanos / 1e6:.1f} ms"

    def phrase(key):
        if key == "echo":
            if worst[key] is None:
                return "placed by clock echo"
            if unbounded[key]:
                return f"placed by clock echo (mapping within ±{milliseconds(worst[key])}; the board gives no uncertainty for its own time)"
            return f"placed by clock echo, within ±{milliseconds(worst[key])}"
        if key == "arrival_estimate":
            return "placed by arrival estimate (the link's transit time is not measured)"
        return "stamped on arrival: the board sent no time of its own"

    used = [key for key in ("echo", "arrival_estimate", "arrival") if counts[key]]
    if len(used) == 1:
        text = "Timing: " + phrase(used[0]) + "."
    else:
        text = "Timing: " + "; ".join(f"{counts[key]} of {total} readings {phrase(key)}" for key in used) + "."
    method = used[0] if len(used) == 1 else "mixed"
    return {
        "method": method,
        "text": text,
        "uncertainty_seconds": None if method != "echo" or worst["echo"] is None or unbounded["echo"] else worst["echo"] / NANOS,
        "readings": total,
    }


def list_episode_directories(root):
    """Episode directories under root, by name. Downloads in progress
    (<id>.partial) and anything without a manifest are left out."""
    try:
        entries = sorted(os.listdir(root))
    except OSError:
        return []
    found = []
    for entry in entries:
        if not EPISODE_NAME.match(entry) or entry.endswith(".partial"):
            continue
        path = os.path.join(root, entry)
        if os.path.isdir(path) and os.path.isfile(os.path.join(path, "manifest.json")):
            found.append(path)
    return found


def directory_signature(directory):
    """Changes when any file of the episode changes; the cache key."""
    signature = []
    for folder, _, files in os.walk(directory):
        for name in sorted(files):
            path = os.path.join(folder, name)
            try:
                stat = os.stat(path)
            except OSError:
                continue
            signature.append((os.path.relpath(path, directory), stat.st_size, stat.st_mtime_ns))
    return tuple(sorted(signature))
