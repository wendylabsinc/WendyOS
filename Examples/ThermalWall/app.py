"""Thermal Wall: a live wall of thermal sensors with alert rules.

Wendy Net delivers thermal sensors on small boards to this device as ROS 2
topics. This app shows them side by side, lets the viewer set rules in the
dashboard, and when a rule fires it does two things off one event: it shows
a (mock) alert, and it emits a Wendy Data event that an armed campaign uses
as its trigger to record an episode.

Wiring and the HTTP API live here. The parts:

    sources/    where readings come from (live ROS 2, or simulated), and
                the cameras beside them (sources/camera.py)
    decode.py   the decode table: image encoding -> degrees Celsius
    sensors.py  per-sensor state
    rules.py    rule validation, wording and the firing engine
    store.py    the file that keeps rules and names across restarts
    moments.py  recorded moments for replay: downloaded episodes
                (episodes.py, mcapfile.py, cdr.py), fetched by fetcher.py
    campaign.py the campaign file for the sensors the wall sees
"""

from __future__ import annotations

import json
import logging
import os
import re
import signal
import threading
import time
import urllib.parse
import uuid
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import campaign as campaign_module
import moments as moments_module
import rules as rules_module
import sensors as sensors_module
import wendydata
from fetcher import EpisodeFetcher
from sources import camera as camera_module
from sources import MODE_NONE, MODE_ROS2, MODE_SIM, MODES, NoSource
from store import Store

log = logging.getLogger("thermalwall")

APP_DIR = os.path.dirname(os.path.abspath(__file__))

# The alert is a mock: this demo sends no notification to anyone.
DELIVERY_MOCK = "mock: nothing was sent"
WENDY_DATA_UNAVAILABLE = "Wendy Data not available"

MAX_BODY_BYTES = 64 * 1024
MAX_NAME_CHARS = 80
ALERTS_IN_STATE = 50
ID_PATTERN = re.compile(r"^[A-Za-z0-9_-]{1,64}$")
MOMENT_ID_PATTERN = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$")
CAMERA_ID_PATTERN = re.compile(r"^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$")

TEXT = "text/plain; charset=utf-8"
JSON = "application/json; charset=utf-8"
YAML = "application/yaml; charset=utf-8"
JPEG = "image/jpeg"


class ApiError(Exception):
    """A request that cannot be served; the message is plain text for the caller."""

    def __init__(self, status: int, message: str):
        super().__init__(message)
        self.status = status
        self.message = message


# --------------------------------------------------------------------------
# Configuration


class Config:
    """Everything the environment decides. Nothing about sensors lives here."""

    def __init__(self, env):
        self.mode = env.get("THERMAL_WALL_SOURCE", MODE_ROS2).strip().lower() or MODE_ROS2
        if self.mode not in MODES:
            raise SystemExit(f"THERMAL_WALL_SOURCE must be one of {', '.join(MODES)}; got {self.mode!r}")
        self.host = env.get("HOST", "127.0.0.1")
        self.port = int(_number(env, "PORT", 18090, 1, 65535))
        self.event_name = env.get("THERMAL_WALL_EVENT", "").strip() or "thermal_alert"
        self.state_dir = env.get("THERMAL_WALL_STATE_DIR", "").strip() or os.path.join(APP_DIR, "state")
        self.stale_seconds = _number(env, "THERMAL_WALL_STALE_SECONDS", 3.0, 0.5, 3600)
        self.rescan_seconds = _number(env, "THERMAL_WALL_RESCAN_SECONDS", 3.0, 0.5, 300)
        self.tick_seconds = _number(env, "THERMAL_WALL_TICK_SECONDS", 0.2, 0.05, 5)
        self.sim_sensors = int(_number(env, "THERMAL_WALL_SIM_SENSORS", 6, 1, 64))
        self.sim_hot_period = _number(env, "THERMAL_WALL_SIM_HOT_PERIOD", 40.0, 20, 3600)
        self.sim_moment_seconds = _number(env, "THERMAL_WALL_SIM_MOMENT_SECONDS", 5.0, 1, 30)
        # Moments: where downloaded episodes are, and the device to fetch them from.
        self.episodes_dir = env.get("THERMAL_WALL_EPISODES_DIR", "").strip() or os.path.join(APP_DIR, "episodes")
        self.device = env.get("THERMAL_WALL_DEVICE", "").strip()
        self.fetch_seconds = _number(env, "THERMAL_WALL_FETCH_SECONDS", 20.0, 5, 3600)
        self.wendy_cli = env.get("THERMAL_WALL_WENDY_CLI", "").strip() or "wendy"
        self.campaign_name = env.get("THERMAL_WALL_CAMPAIGN", "").strip() or campaign_module.DEFAULT_NAME
        # Cameras are shown beside the sensors unless this says otherwise.
        self.cameras = env.get("THERMAL_WALL_CAMERAS", "on").strip().lower() not in ("off", "0", "false", "no")


def _number(env, name, default, low, high) -> float:
    raw = env.get(name, "").strip()
    if not raw:
        return float(default)
    try:
        value = float(raw)
    except ValueError:
        raise SystemExit(f"{name} must be a number; got {raw!r}")
    if not low <= value <= high:
        raise SystemExit(f"{name} must be between {low:g} and {high:g}; got {raw!r}")
    return value


def make_source(config: Config, hub):
    if config.mode == MODE_NONE:
        return NoSource()
    if config.mode == MODE_SIM:
        from sources.sim import SimSource

        return SimSource(hub, count=config.sim_sensors, hot_period=config.sim_hot_period)
    # Importing this module does not import rclpy; starting the source does.
    from sources.ros2 import Ros2Source

    return Ros2Source(hub, rescan_seconds=config.rescan_seconds)


def make_camera_source(config: Config, camera_hub):
    """The source of the cameras shown beside the sensors, or None.

    Live mode reads the video nodes the agent gives the app; simulated mode
    has one simulated camera and never opens a real one; a wall that only
    replays has no live cameras."""
    if not config.cameras or config.mode == MODE_NONE:
        return None
    if config.mode == MODE_SIM:
        return camera_module.SimCameraSource(camera_hub)
    return camera_module.CameraSource(camera_hub, rescan_seconds=config.rescan_seconds)


# --------------------------------------------------------------------------
# The Wendy Data event


def build_alert_event(event_name: str, alert: dict) -> dict:
    """The Wendy Data "event" record for one fired rule.

    A campaign that lists `- event: <event_name>` under capture.triggers
    starts an episode on it, and the record itself lands in the episode's
    events.jsonl.
    """
    return wendydata.build_event(
        event_name,
        {
            "sensor_id": alert["sensor_id"],
            "sensor_name": alert["sensor_name"],
            "metric": alert["metric"],
            "value": alert["value"],
            "threshold": alert["threshold"],
            "rule_id": alert["rule_id"],
        },
    )


class WendyDataEmitter:
    """Sends the event over the app's data socket and reports the ack state."""

    def __init__(self, event_name: str, path: str | None = None):
        self.event_name = event_name
        self._path = path or wendydata.socket_path()
        self._client = wendydata.DataSocketClient(self._path)
        self._lock = threading.Lock()

    def emit(self, alert: dict) -> str:
        """Returns "buffered", "recorded" or "rejected", or that there is no Wendy Data."""
        if not os.path.exists(self._path):
            return WENDY_DATA_UNAVAILABLE
        try:
            with self._lock:
                state = self._client.send(build_alert_event(self.event_name, alert))
        except Exception:
            log.exception("could not send the %s event", self.event_name)
            return WENDY_DATA_UNAVAILABLE
        return state or WENDY_DATA_UNAVAILABLE

    def close(self) -> None:
        with self._lock:
            self._client.close()


# --------------------------------------------------------------------------
# The wall: state, rules, alerts and the API


class Raw:
    """An answer that is not JSON."""

    def __init__(self, status: int, content_type: str, body, headers=None):
        self.status = status
        self.content_type = content_type
        self.body = body.encode("utf-8") if isinstance(body, str) else body
        self.headers = headers or {}


class Answer(tuple):
    """What handle() returns: (status, content type, body bytes), with any
    extra response headers in .headers."""

    headers = {}

    @classmethod
    def of(cls, status, content_type, body, headers=None):
        answer = cls((status, content_type, body))
        answer.headers = headers or {}
        return answer


class ThermalWall:
    def __init__(
        self,
        mode,
        hub,
        source,
        store,
        emitter,
        clock=time.monotonic,
        wall_clock=time.time,
        alert_log=200,
        library=None,
        recorder=None,
        fetcher=None,
        campaign_name=campaign_module.DEFAULT_NAME,
        cameras=None,
    ):
        self.mode = mode
        # The cameras beside the sensors; an empty hub when there are none.
        self._cameras = cameras if cameras is not None else camera_module.CameraHub()
        # Moments: episodes from a directory, plus simulated ones in sim mode.
        self._recorder = recorder
        self._moments = moments_module.MomentStore(library or moments_module.EpisodeLibrary(None), recorder)
        self._fetcher = fetcher
        self._campaign_name = campaign_name
        self._hub = hub
        self._source = source
        self._store = store
        self._emitter = emitter
        self._clock = clock
        self._wall_clock = wall_clock
        self._alert_log = alert_log
        self._lock = threading.RLock()
        self._engine = rules_module.RuleEngine()
        self._rules, self._names = store.load()
        self._alerts = []  # oldest first
        self._storage_error = store.load_problem

    # ---- names

    def default_name_of(self, item_id: str) -> str:
        """The name a sensor or a camera has until the user gives it one."""
        return self._cameras.default_name(item_id) or sensors_module.default_name(item_id)

    def name_of(self, sensor_id: str) -> str:
        return self._names.get(sensor_id) or self.default_name_of(sensor_id)

    def _rule_text(self, rule: dict) -> str:
        return rules_module.describe(rule, self.name_of(rule["sensor"]))

    # ---- the rule engine step

    def tick(self) -> None:
        """Judge every rule against the latest readings; raise alerts for new firings."""
        views = self._hub.snapshot()
        now = self._clock()
        with self._lock:
            firings = self._engine.evaluate(self._rules, views, now)
            alerts = [self._new_alert(firing) for firing in firings]
        if self._recorder is not None:
            # Rehearsal without a device: keep the simulator's frames around
            # each firing as a simulated moment.
            for alert in alerts:
                alert["moment_id"] = self._recorder.trigger(dict(alert, event_name=self._emitter.event_name), now, alert["time"])
            completed = self._recorder.observe(views, now)
            if completed:
                with self._lock:
                    for alert in self._alerts:
                        if alert["moment_id"] in completed:
                            alert["moment_ready"] = True
        for alert in alerts:
            # The event is the currency: the pop-up and the campaign both
            # hang off it. Sent outside the lock; the socket may be slow.
            alert["wendy_data"] = self._emitter.emit(alert)
            with self._lock:
                self._alerts.append(alert)
                del self._alerts[: -self._alert_log]
            log.info(
                "alert: %s; %s measured %.2f; recipient %s; delivery %s; event %s: %s",
                alert["rule_text"],
                alert["sensor_name"],
                alert["value"],
                alert["recipient"],
                alert["delivery"],
                self._emitter.event_name,
                alert["wendy_data"],
            )

    def _new_alert(self, firing) -> dict:
        rule = firing.rule
        return {
            "id": uuid.uuid4().hex[:12],
            "time": self._wall_clock(),
            "rule_id": rule["id"],
            "rule_text": self._rule_text(rule),
            "sensor_id": firing.sensor.id,
            "sensor_name": self.name_of(firing.sensor.id),
            "metric": rule["metric"],
            "comparison": rule["comparison"],
            "value": round(firing.value, 2),
            "threshold": rule["threshold"],
            "recipient": rule["recipient"],
            "delivery": DELIVERY_MOCK,
            "wendy_data": None,
            "acknowledged": False,
            # Set in simulated mode: the simulated moment kept for this alert.
            "moment_id": None,
            "moment_ready": False,
        }

    # ---- state for the page

    def state(self) -> dict:
        views = self._hub.snapshot()
        with self._lock:
            firing = self._engine.firing()
            present = {view.id for view in views}
            return {
                "mode": self.mode,
                "source_error": self._source.error,
                # What the live ROS 2 source last read from the graph; None
                # for a source that has no graph (simulated, replay only).
                "graph": getattr(self._source, "graph", None),
                "storage_error": self._storage_error,
                "event_name": self._emitter.event_name,
                "server_time": self._wall_clock(),
                "stale_after_seconds": self._hub.stale_after,
                "sensors": [self._sensor_json(view, firing) for view in views],
                # Cameras are listed without their pictures; a picture is
                # fetched from /api/cameras/<id>/frame.jpg.
                "cameras": [self._camera_json(view) for view in self._cameras.snapshot()],
                "rules": [self._rule_json(rule, firing, present) for rule in self._rules],
                "alerts": list(reversed(self._alerts[-ALERTS_IN_STATE:])),
            }

    def _camera_json(self, view) -> dict:
        return {
            "id": view.id,
            "name": self.name_of(view.id),
            "default_name": view.default_name,
            "custom_name": self._names.get(view.id),
            "node": view.node,
            "width": view.width,
            "height": view.height,
            "frames_per_second": round(view.fps, 1),
            # When the latest picture was taken, in Unix seconds, and whether
            # that is the frame's own stamp or only the time it arrived.
            "capture_time": view.capture_time,
            "capture_clock": view.capture_clock,
            "age_seconds": None if view.capture_time is None else round(max(0.0, self._wall_clock() - view.capture_time), 1),
            "quiet_seconds": round(view.quiet, 1),
            "stale": view.stale,
            "problem": view.problem,
            "simulated": view.simulated,
            # Counts the pictures taken in; the page fetches one when it changes.
            "frame": view.frames,
        }

    def camera_frame(self, camera_id: str):
        """The latest picture of a camera, as it came from the camera."""
        latest = self._cameras.latest(camera_id)
        if latest is None:
            raise ApiError(404, f"no such camera: {camera_id}")
        if self._cameras.is_simulated(camera_id):
            # A simulated camera has no picture; the page draws one itself.
            raise ApiError(404, f"camera {camera_id} is simulated and has no picture")
        jpeg, captured = latest
        if jpeg is None:
            raise ApiError(404, f"camera {camera_id} has delivered no picture yet")
        return Raw(200, JPEG, jpeg, {"X-Capture-Time": f"{captured:.6f}"})

    def _sensor_json(self, view, firing) -> dict:
        stats = view.stats
        return {
            "id": view.id,
            "name": self.name_of(view.id),
            "default_name": sensors_module.default_name(view.id),
            "custom_name": self._names.get(view.id),
            "status": view.status,
            "detail": view.detail,
            "encoding": view.encoding,
            "width": view.width,
            "height": view.height,
            "grid": None if view.values is None else [None if v is None else round(v, 1) for v in view.values],
            "min": None if stats is None else round(stats["min"], 1),
            "average": None if stats is None else round(stats["average"], 1),
            "max": None if stats is None else round(stats["max"], 1),
            "hot": None if stats is None else list(stats["hot"]),
            "age_seconds": round(view.age, 1),
            "stale": view.stale,
            "firing_rules": sorted(rule_id for rule_id, sensor_id in firing if sensor_id == view.id),
        }

    def _rule_json(self, rule: dict, firing, present) -> dict:
        out = dict(rule)
        out["text"] = self._rule_text(rule)
        out["sensor_name"] = None if rule["sensor"] == rules_module.ANY_SENSOR else self.name_of(rule["sensor"])
        out["sensor_present"] = rule["sensor"] == rules_module.ANY_SENSOR or rule["sensor"] in present
        out["firing_sensors"] = sorted(sensor_id for rule_id, sensor_id in firing if rule_id == rule["id"])
        return out

    # ---- persistence

    def _save(self) -> None:
        try:
            self._store.save(self._rules, self._names)
            self._storage_error = None
        except OSError as exc:
            self._storage_error = f"Rules and names are not being saved: {exc}"
            log.error(self._storage_error)

    # ---- API handlers; each returns (status, JSON-serialisable body)

    def rename_sensor(self, body: dict):
        unknown = sorted(set(body) - {"id", "name"})
        if unknown:
            raise ApiError(400, "unknown field: " + ", ".join(unknown))
        sensor_id = body.get("id")
        if not isinstance(sensor_id, str) or not sensor_id:
            raise ApiError(400, "id must be the sensor's id")
        name = body.get("name")
        if not isinstance(name, str):
            raise ApiError(400, "name must be text; an empty name clears it")
        name = " ".join(name.split())
        if len(name) > MAX_NAME_CHARS:
            raise ApiError(400, f"name must be at most {MAX_NAME_CHARS} characters")
        known = {view.id for view in self._hub.snapshot()} | self._moments.sensor_ids() | self._cameras.ids()
        with self._lock:
            known.update(self._names)
            known.update(rule["sensor"] for rule in self._rules if rule["sensor"] != rules_module.ANY_SENSOR)
            if sensor_id not in known:
                raise ApiError(404, f"no such sensor: {sensor_id}")
            if name:
                self._names[sensor_id] = name
            else:
                self._names.pop(sensor_id, None)
            self._save()
            return 200, {
                "id": sensor_id,
                "name": self.name_of(sensor_id),
                "default_name": self.default_name_of(sensor_id),
                "custom_name": self._names.get(sensor_id),
            }

    def create_rule(self, body: dict):
        rule = self._parse_rule(body)
        rule["id"] = uuid.uuid4().hex[:8]
        with self._lock:
            self._rules.append(rule)
            self._save()
            return 201, self._rule_json(rule, set(), {view.id for view in self._hub.snapshot()})

    def update_rule(self, rule_id: str, body: dict):
        rule = self._parse_rule(body)
        rule["id"] = rule_id
        with self._lock:
            index = self._rule_index(rule_id)
            self._rules[index] = rule
            # An edited rule is a new rule: it has to hold all over again.
            self._engine.forget_rule(rule_id)
            self._save()
            return 200, self._rule_json(rule, set(), {view.id for view in self._hub.snapshot()})

    def delete_rule(self, rule_id: str):
        with self._lock:
            del self._rules[self._rule_index(rule_id)]
            self._engine.forget_rule(rule_id)
            self._save()
            return 200, {"deleted": rule_id}

    def acknowledge_alert(self, alert_id: str):
        with self._lock:
            for alert in self._alerts:
                if alert["id"] == alert_id:
                    alert["acknowledged"] = True
                    return 200, alert
        raise ApiError(404, f"no such alert: {alert_id}")

    @staticmethod
    def _parse_rule(body: dict) -> dict:
        try:
            return rules_module.parse_rule(body)
        except rules_module.ValidationError as exc:
            raise ApiError(400, str(exc))

    def _rule_index(self, rule_id: str) -> int:
        for index, rule in enumerate(self._rules):
            if rule["id"] == rule_id:
                return index
        raise ApiError(404, f"no such rule: {rule_id}")

    # ---- routing

    def handle(self, method: str, path: str, body: bytes = b"", query: str = ""):
        """Serve one API request. Returns an Answer: (status, content type,
        body bytes), with any extra response headers in .headers."""
        try:
            answer = self._route(method, path, body, query)
        except ApiError as exc:
            return Answer.of(exc.status, TEXT, (exc.message + "\n").encode("utf-8"))
        if isinstance(answer, Raw):
            return Answer.of(answer.status, answer.content_type, answer.body, answer.headers)
        status, payload = answer
        return Answer.of(status, JSON, json.dumps(payload, ensure_ascii=False, separators=(",", ":")).encode("utf-8"))

    # ---- moments and the campaign file

    def moments(self):
        return 200, {
            "mode": self.mode,
            "episodes_dir": self._moments.library.root,
            "fetch": self._fetcher.status() if self._fetcher is not None else None,
            "moments": self._moments.list(self.name_of),
        }

    def moment(self, moment_id: str):
        found = self._moments.detail(moment_id, self.name_of)
        if found is None:
            raise ApiError(404, f"no such moment: {moment_id}")
        return 200, found

    def campaign_file(self, query: str):
        """A campaign for the temperature sensors the wall sees right now."""
        params = urllib.parse.parse_qs(query, keep_blank_values=True)
        unknown = sorted(set(params) - {"buffer", "after"})
        if unknown:
            raise ApiError(400, "unknown parameter: " + ", ".join(unknown))
        seconds = {}
        for key in ("buffer", "after"):
            try:
                seconds[key] = float(params.get(key, ["5"])[-1])
            except ValueError:
                raise ApiError(400, f"{key} must be a number of seconds")
            if seconds[key] != seconds[key] or seconds[key] in (float("inf"), float("-inf")):
                raise ApiError(400, f"{key} must be a number of seconds")
        readable = (sensors_module.STATUS_OK, sensors_module.STATUS_WAITING)
        topics = [view.id for view in self._hub.snapshot() if view.status in readable]
        if not topics:
            raise ApiError(409, "the wall sees no temperature sensor yet, and a campaign needs at least one source")
        try:
            text = campaign_module.render(
                topics,
                self._emitter.event_name,
                seconds["buffer"],
                seconds["after"],
                name=self._campaign_name,
                simulated=self.mode == MODE_SIM,
            )
        except campaign_module.CampaignError as exc:
            raise ApiError(400, str(exc))
        return Raw(200, YAML, text)

    def _route(self, method: str, path: str, body: bytes, query: str = ""):
        parts = [part for part in path.split("/") if part]
        if parts[:1] != ["api"]:
            raise ApiError(404, "not found")
        route = parts[1:]

        if route == ["state"]:
            _allow(method, "GET")
            return 200, self.state()
        if route == ["moments"]:
            _allow(method, "GET")
            return self.moments()
        if len(route) == 2 and route[0] == "moments":
            _allow(method, "GET")
            if not MOMENT_ID_PATTERN.match(route[1]):
                raise ApiError(400, "not a valid moment id")
            return self.moment(route[1])
        if len(route) == 3 and route[0] == "cameras" and route[2] == "frame.jpg":
            _allow(method, "GET")
            if not CAMERA_ID_PATTERN.match(route[1]):
                raise ApiError(400, "not a valid camera id")
            return self.camera_frame(route[1])
        if route == ["campaign.yaml"]:
            _allow(method, "GET")
            return self.campaign_file(query)
        if route == ["sensors", "name"]:
            _allow(method, "PUT")
            return self.rename_sensor(_json_object(body))
        if route == ["rules"]:
            _allow(method, "POST")
            return self.create_rule(_json_object(body))
        if len(route) == 2 and route[0] == "rules":
            _allow(method, "PUT", "DELETE")
            rule_id = _checked_id(route[1], "rule")
            if method == "DELETE":
                return self.delete_rule(rule_id)
            return self.update_rule(rule_id, _json_object(body))
        if len(route) == 3 and route[0] == "alerts" and route[2] == "ack":
            _allow(method, "POST")
            return self.acknowledge_alert(_checked_id(route[1], "alert"))
        raise ApiError(404, "not found")


def _allow(method: str, *allowed: str) -> None:
    if method not in allowed:
        raise ApiError(405, "use " + " or ".join(allowed))


def _checked_id(value: str, what: str) -> str:
    if not ID_PATTERN.match(value):
        raise ApiError(400, f"not a valid {what} id")
    return value


def _json_object(body: bytes) -> dict:
    if not body:
        raise ApiError(400, "a JSON body is required")
    try:
        value = json.loads(body.decode("utf-8"))
    except (UnicodeDecodeError, ValueError):
        raise ApiError(400, "the body is not valid JSON")
    if not isinstance(value, dict):
        raise ApiError(400, "the body must be a JSON object")
    return value


# --------------------------------------------------------------------------
# HTTP


def make_handler(wall: ThermalWall, page_path: str):
    class Handler(BaseHTTPRequestHandler):
        server_version = "ThermalWall"

        def _serve(self):
            path, _, query = self.path.partition("?")
            if self.command == "GET" and path in ("/", "/index.html"):
                with open(page_path, "rb") as handle:
                    return self._send(200, "text/html; charset=utf-8", handle.read())
            try:
                length = int(self.headers.get("Content-Length") or 0)
            except ValueError:
                return self._send(400, TEXT, b"Content-Length is not a number\n")
            if length < 0 or length > MAX_BODY_BYTES:
                return self._send(400, TEXT, b"the body is too large\n")
            body = self.rfile.read(length) if length else b""
            headers = {}
            try:
                answer = wall.handle(self.command, path, body, query)
                status, content_type, payload = answer
                headers = answer.headers
            except Exception:
                log.exception("request failed: %s %s", self.command, path)
                status, content_type, payload = 500, TEXT, b"internal error\n"
            self._send(status, content_type, payload, headers)

        do_GET = do_POST = do_PUT = do_DELETE = _serve

        def _send(self, status: int, content_type: str, payload: bytes, headers=None):
            self.send_response(status)
            self.send_header("Content-Type", content_type)
            self.send_header("Content-Length", str(len(payload)))
            # Nothing here may be cached: state, pictures and the page change.
            self.send_header("Cache-Control", "no-store")
            for name, value in (headers or {}).items():
                self.send_header(name, value)
            self.end_headers()
            self.wfile.write(payload)

        def log_request(self, code="-", size="-"):
            # The page polls three times a second; log only what went wrong.
            if isinstance(code, int) and code >= 400:
                super().log_request(code, size)

    return Handler


def main() -> None:
    logging.basicConfig(level=logging.INFO, format="%(asctime)s %(levelname)s %(name)s: %(message)s")
    config = Config(os.environ)

    hub = sensors_module.SensorHub(config.stale_seconds)
    source = make_source(config, hub)
    camera_hub = camera_module.CameraHub(config.stale_seconds)
    camera_source = make_camera_source(config, camera_hub)
    emitter = WendyDataEmitter(config.event_name)
    recorder = None
    if config.mode == MODE_SIM:
        recorder = moments_module.SimMomentRecorder(config.sim_moment_seconds, config.sim_moment_seconds)
    fetcher = None
    if config.device:
        fetcher = EpisodeFetcher(config.device, config.episodes_dir, cli=config.wendy_cli, interval=config.fetch_seconds)
    wall = ThermalWall(
        config.mode,
        hub,
        source,
        Store(config.state_dir),
        emitter,
        library=moments_module.EpisodeLibrary(config.episodes_dir),
        recorder=recorder,
        fetcher=fetcher,
        campaign_name=config.campaign_name,
        cameras=camera_hub,
    )

    stopping = threading.Event()

    def run_rules():
        while not stopping.wait(config.tick_seconds):
            try:
                wall.tick()
            except Exception:
                log.exception("rule engine step failed")

    server = ThreadingHTTPServer((config.host, config.port), make_handler(wall, os.path.join(APP_DIR, "static", "index.html")))
    server.daemon_threads = True
    signal.signal(signal.SIGTERM, lambda *_: threading.Thread(target=server.shutdown, daemon=True).start())

    source.start()
    threading.Thread(target=run_rules, name="rules", daemon=True).start()
    label = {MODE_SIM: "simulated sensors", MODE_NONE: "no live source, replay only"}.get(config.mode, "live ROS 2 sensors")
    log.info("Thermal Wall on http://%s:%d (%s); rules and names in %s", config.host, config.port, label, config.state_dir)
    log.info("a fired rule emits the Wendy Data event %r", config.event_name)
    log.info("moments are read from %s", config.episodes_dir)
    if fetcher is not None:
        log.info("episodes of %s are fetched every %g s with %r", config.device, config.fetch_seconds, config.wendy_cli)
        fetcher.start()
    if camera_source is not None:
        log.info("cameras: %s", "one simulated camera" if camera_source.simulated else "every MJPG video node this app is given")
        camera_source.start()
    elif config.mode != MODE_NONE:
        log.info("cameras: switched off (THERMAL_WALL_CAMERAS)")
    try:
        server.serve_forever()
    except KeyboardInterrupt:
        pass
    finally:
        stopping.set()
        server.server_close()
        source.stop()
        emitter.close()
        if fetcher is not None:
            fetcher.stop()
        if camera_source is not None:
            camera_source.stop()


if __name__ == "__main__":
    main()
