"""Moments: recorded stretches of the wall around a trigger, for replay.

A moment is either a downloaded Wendy Data episode (episodes.py) or, in
simulated mode, a few seconds of the simulator's frames kept when a rule
fired, so the whole flow can be rehearsed without a device. Both come out of
here in one shape for the page: per sensor, the times its readings were taken
relative to the trigger and the grids in degrees Celsius.
"""

from __future__ import annotations

import collections
import os
import threading

import cdr
import decode
import episodes
import sensors as sensors_module

KIND_EPISODE = "episode"
KIND_SIMULATED = "simulated"
SIM_LABEL = "simulated moment, not a Wendy Data episode"

# The most grids one replay payload carries, over all its sensors. A 32x24
# grid is about 4 kB of JSON, so this is a few megabytes at most.
MAX_READINGS = 1200
MIN_READINGS_PER_SENSOR = 20


def nearest_trigger(times, budget):
    """The indices of the `budget` readings nearest the trigger, in order.

    Half the budget goes to each side of time zero; a side with fewer
    readings than its half leaves the rest to the other.
    """
    if len(times) <= budget:
        return list(range(len(times)))
    split = next((i for i, t in enumerate(times) if t >= 0), len(times))
    before, after = split, len(times) - split
    take_before = min(before, budget // 2)
    take_after = min(after, budget - take_before)
    take_before = min(before, budget - take_after)
    return list(range(split - take_before, split + take_after))


def visible_tracks(tracks):
    """The tracks the wall shows: a picture topic is left out when the same
    sensor also has a topic that is not a picture, as on the live wall."""
    pictures = {topic for topic, track in tracks.items() if decode.is_picture(track.encoding())}
    groups = {sensors_module.sensor_group(topic) for topic in tracks if topic not in pictures}
    shown = [t for topic, t in tracks.items() if not (topic in pictures and sensors_module.sensor_group(topic) in groups)]
    shown.sort(key=lambda track: sensors_module.wall_order(track.id))
    return shown


def summary(moment_id, kind, tracks, trigger_time, campaign, trigger_reason, problem, starts_at_trigger):
    shown = visible_tracks(tracks)
    edges = [t for track in shown for t in (track.times[:1] + track.times[-1:])]
    return {
        "id": moment_id,
        "kind": kind,
        "label": SIM_LABEL if kind == KIND_SIMULATED else None,
        "trigger_time": trigger_time,
        "campaign": campaign,
        "trigger_reason": trigger_reason,
        "before_seconds": round(max(0.0, -min(edges)), 3) if edges else 0.0,
        "after_seconds": round(max(0.0, max(edges)), 3) if edges else 0.0,
        "sensors": [{"id": track.id, "readings": len(track.times)} for track in shown],
        "problem": problem,
        "starts_at_trigger": starts_at_trigger,
    }


def _named(summary_dict, name_of):
    out = dict(summary_dict)
    out["sensors"] = [dict(sensor, name=name_of(sensor["id"])) for sensor in summary_dict["sensors"]]
    return out


def detail(summary_dict, tracks, name_of, trigger_sensor, events, timing, max_readings=MAX_READINGS):
    """The replay payload of one moment."""
    shown = visible_tracks(tracks)
    budget = max(MIN_READINGS_PER_SENSOR, max_readings // max(1, len(shown)))
    longest = max((len(track.times) for track in shown), default=0)
    out = _named(summary_dict, name_of)
    out["sensors"] = []
    kept_edges = []
    for track in shown:
        sensor = {
            "id": track.id,
            "name": name_of(track.id),
            "default_name": sensors_module.default_name(track.id),
            "status": sensors_module.STATUS_OK,
            "detail": "",
            "encoding": "",
            "width": 0,
            "height": 0,
            "readings": len(track.times),
            "times": [],
            "grids": [],
            "min": [],
            "average": [],
            "max": [],
            "hot": [],
            "timing": episodes.timing_facts(timing.get(track.id)) if timing else None,
            "is_trigger": track.id == trigger_sensor,
        }
        skipped = 0
        for index in nearest_trigger(track.times, budget):
            try:
                encoding, width, height, values = track.reading(index)
            except decode.UnsupportedEncoding as exc:
                # Never guessed at: the tile says the format and shows no numbers.
                sensor.update(status=sensors_module.STATUS_UNSUPPORTED, detail=str(exc), encoding=exc.encoding)
                sensor.update(times=[], grids=[], min=[], average=[], max=[], hot=[])
                break
            except (decode.MalformedFrame, cdr.CdrError):
                skipped += 1
                continue
            stats = decode.grid_stats(values, width)
            sensor["encoding"], sensor["width"], sensor["height"] = encoding, width, height
            sensor["times"].append(round(track.times[index], 3))
            sensor["grids"].append([None if v is None else round(v, 1) for v in values])
            for key in ("min", "average", "max"):
                sensor[key].append(None if stats is None else round(stats[key], 1))
            sensor["hot"].append(None if stats is None else list(stats["hot"]))
        if skipped and sensor["status"] == sensors_module.STATUS_OK:
            if not sensor["times"]:
                sensor.update(status=sensors_module.STATUS_MALFORMED, detail="no reading of this sensor could be decoded")
            else:
                sensor["detail"] = f"{skipped} readings could not be decoded and are left out"
        if sensor["times"]:
            kept_edges += [sensor["times"][0], sensor["times"][-1]]
        out["sensors"].append(sensor)

    out["capped"] = None
    if longest > budget and kept_edges:
        out["capped"] = (
            f"This moment is long. It shows the {budget} readings of each sensor nearest the trigger, "
            f"from {min(kept_edges):+.1f} s to {max(kept_edges):+.1f} s; the recording runs from "
            f"{0.0 - summary_dict['before_seconds']:+.1f} s to {summary_dict['after_seconds']:+.1f} s "
            f"with up to {longest} readings a sensor."
        )
    out["trigger_sensor"] = trigger_sensor
    out["events"] = [{"t": round(e["t"], 3), "name": e["name"], "attributes": e["attributes"]} for e in events]
    out["note"] = episodes.STARTS_AT_TRIGGER_NOTE if summary_dict["starts_at_trigger"] else None
    return out


# --------------------------------------------------------------------------
# Episodes from a directory


class EpisodeLibrary:
    """The episode directories under one root, read on demand and cached."""

    def __init__(self, root, loaded=2):
        self.root = root
        self._lock = threading.Lock()
        self._summaries = {}  # directory -> (signature, summary dict)
        self._loaded = collections.OrderedDict()  # directory -> (signature, Episode)
        self._keep = loaded

    def _episode(self, directory, signature):
        cached = self._loaded.get(directory)
        if cached and cached[0] == signature:
            self._loaded.move_to_end(directory)
            return cached[1]
        episode = episodes.load_episode(directory)
        self._loaded[directory] = (signature, episode)
        while len(self._loaded) > self._keep:
            self._loaded.popitem(last=False)
        return episode

    @staticmethod
    def _summary(episode):
        return summary(
            episode.id,
            KIND_EPISODE,
            episode.tracks,
            episode.trigger_time,
            episode.campaign,
            episode.trigger_reason,
            episode.problem,
            episode.starts_at_trigger(),
        )

    def summaries(self):
        if not self.root:
            return []
        out = []
        with self._lock:
            directories = episodes.list_episode_directories(self.root)
            for directory in directories:
                signature = episodes.directory_signature(directory)
                cached = self._summaries.get(directory)
                if not cached or cached[0] != signature:
                    cached = (signature, self._summary(self._episode(directory, signature)))
                    self._summaries[directory] = cached
                out.append(cached[1])
            for gone in set(self._summaries) - set(directories):
                del self._summaries[gone]
                self._loaded.pop(gone, None)
        return out

    def load(self, moment_id):
        """(summary, Episode) for an episode directory's name, or None."""
        if not self.root:
            return None
        with self._lock:
            for directory in episodes.list_episode_directories(self.root):
                if os.path.basename(directory) == moment_id:
                    signature = episodes.directory_signature(directory)
                    episode = self._episode(directory, signature)
                    return self._summary(episode), episode
        return None


# --------------------------------------------------------------------------
# Simulated moments


class _SimTrack:
    def __init__(self, topic):
        self.id = topic
        self.times = []
        self._readings = []

    def add(self, seconds, reading):
        self.times.append(seconds)
        self._readings.append(reading)

    def reading(self, index):
        return self._readings[index]

    def encoding(self):
        return self._readings[0][0] if self._readings else ""


class SimMomentRecorder:
    """Keeps a few seconds of the simulator's frames around each fired rule.

    It watches the same sensor snapshots the rule engine judges. A rolling
    buffer holds the last `before` seconds; when a rule fires, that buffer and
    the next `after` seconds become a moment.
    """

    def __init__(self, before=5.0, after=5.0, keep=10):
        self.before = float(before)
        self.after = float(after)
        self._lock = threading.Lock()
        self._buffer = collections.deque()  # (frame time, topic, reading)
        self._last = {}  # topic -> time of the last frame taken in
        self._pending = []
        self._finished = collections.deque(maxlen=keep)
        self._count = 0

    def observe(self, views, now):
        """Take in the frames that are new since the last call; return the
        moments that have just been completed."""
        completed = []
        with self._lock:
            for view in views:
                if view.status != sensors_module.STATUS_OK or view.values is None or view.frame_time is None:
                    continue
                if self._last.get(view.id) == view.frame_time:
                    continue
                self._last[view.id] = view.frame_time
                frame = (view.frame_time, view.id, (view.encoding, view.width, view.height, view.values))
                self._buffer.append(frame)
                for moment in self._pending:
                    moment["frames"].append(frame)
            while self._buffer and self._buffer[0][0] < now - self.before:
                self._buffer.popleft()
            for moment in [m for m in self._pending if now >= m["trigger"] + self.after]:
                self._pending.remove(moment)
                self._finished.append(self._finish(moment))
                completed.append(moment["id"])
        return completed

    def trigger(self, alert, now, wall_time):
        """A rule fired: start a moment around this instant. Returns its id."""
        with self._lock:
            self._count += 1
            moment = {
                "id": f"sim-{self._count}",
                "trigger": now,
                "wall": wall_time,
                "alert": dict(alert),
                "frames": list(self._buffer),
            }
            self._pending.append(moment)
            return moment["id"]

    def _finish(self, moment):
        tracks = {}
        for frame_time, topic, reading in moment["frames"]:
            seconds = frame_time - moment["trigger"]
            if seconds < -self.before or seconds > self.after:
                continue
            tracks.setdefault(topic, _SimTrack(topic)).add(seconds, reading)
        alert = moment["alert"]
        return {
            "summary": summary(moment["id"], KIND_SIMULATED, tracks, moment["wall"], "", alert["rule_text"], None, False),
            "tracks": tracks,
            "trigger_sensor": alert["sensor_id"],
            "events": [
                {
                    "t": 0.0,
                    "name": alert.get("event_name", ""),
                    "attributes": {
                        key: alert[key] for key in ("sensor_id", "sensor_name", "metric", "value", "threshold", "rule_id")
                    },
                }
            ],
        }

    def finished(self):
        with self._lock:
            return list(self._finished)


# --------------------------------------------------------------------------


class MomentStore:
    def __init__(self, library, recorder=None):
        self.library = library
        self.recorder = recorder

    def list(self, name_of):
        found = self.library.summaries()
        if self.recorder is not None:
            found = found + [moment["summary"] for moment in self.recorder.finished()]
        found.sort(key=lambda s: (s["trigger_time"] or 0.0, s["id"]), reverse=True)
        return [_named(s, name_of) for s in found]

    def sensor_ids(self):
        """Every sensor that appears in a moment; they can be named too."""
        found = set()
        for moment in self.library.summaries() + ([m["summary"] for m in self.recorder.finished()] if self.recorder else []):
            found.update(sensor["id"] for sensor in moment["sensors"])
        return found

    def detail(self, moment_id, name_of):
        if self.recorder is not None:
            for moment in self.recorder.finished():
                if moment["summary"]["id"] == moment_id:
                    return detail(moment["summary"], moment["tracks"], name_of, moment["trigger_sensor"], moment["events"], None)
        loaded = self.library.load(moment_id)
        if loaded is None:
            return None
        summary_dict, episode = loaded
        return detail(summary_dict, episode.tracks, name_of, episode.trigger_sensor(), episode.events, episode.timing)
