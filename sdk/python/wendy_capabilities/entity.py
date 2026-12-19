"""Typed bindings and live observations for a single physical or virtual object."""
import asyncio
import inspect
import re
import unicodedata
from collections.abc import Callable
from dataclasses import dataclass
from math import isfinite
from time import monotonic, time_ns

ID = re.compile(r"[A-Za-z0-9][A-Za-z0-9_.-]{0,95}")
COLOR = re.compile(r"#[a-fA-F0-9]{6}")
FRAME = re.compile(r"[a-f0-9]{64}")
KINDS = {"light", "switch", "sensor", "camera", "robot", "vacuum", "other"}
RESERVED = {"power", "brightness", "color", "temperature", "navigate", "lookAt"}
MOBILE = {"robot", "vacuum"}


def now_ms():
    return time_ns() // 1_000_000


def text(s, limit=96):
    return (isinstance(s, str) and 0 < len(s) <= limit and s.strip() == s
            and all(not unicodedata.category(c).startswith("C") for c in s)
            and len(s.encode("utf-16-le")) <= 2 * limit)


def identifier(s):
    return text(s) and bool(ID.fullmatch(s)) and s not in ("prototype", "constructor")


def number(n):
    return type(n) in (float, int) and abs(n) <= 2**53 - 1 and isfinite(n)


async def invoke(callback, *args):
    result = callback(*args)
    return await result if inspect.isawaitable(result) else result


@dataclass(frozen=True)
class Target:
    """A picked surface in the named room scan, in metres in its native axes."""

    frame: str
    x: float
    y: float
    z: float


@dataclass(frozen=True)
class Binding:
    name: str
    type: str
    get: Callable | None = None
    setter: Callable | None = None
    min: float | None = None
    max: float | None = None
    unit: str | None = None
    frame: str | None = None
    ready: Callable | None = None

    @property
    def property_value(self):
        return self.type in ("boolean", "number", "color", "text")

    def accepts(self, value):
        if self.type == "boolean":
            return type(value) is bool
        if self.type == "number":
            return number(value) and self.min <= value <= self.max
        if self.type == "color":
            return isinstance(value, str) and bool(COLOR.fullmatch(value))
        if self.type == "text":
            return text(value, 256)
        if self.type == "point":
            return (isinstance(value, dict) and value.keys() == {"frame", "x", "y", "z"}
                    and value["frame"] == self.frame
                    and all(number(value[k]) and abs(value[k]) < 10000 for k in ("x", "y", "z")))
        return self.type == "trigger" and value is None

    def available(self):
        try:
            return self.ready is None or self.ready() is True
        except Exception:
            return False

    def describe(self, value, writable):
        data = {"type": self.type, "name": self.name, "writable": writable}
        for key in ("min", "max", "unit", "frame"):
            if getattr(self, key) is not None:
                data[key] = getattr(self, key)
        if self.property_value:
            data["value"] = value
        return data


class Entity:
    def __init__(self, id: str, name: str, kind: str, ttl: float, notify: Callable):
        if not identifier(id) or not text(name) or kind not in KINDS or not number(ttl) or ttl <= 0:
            raise ValueError("Invalid entity ID, name, kind or expiry")
        self._id, self._name, self._kind = id, name, kind
        self._notify = notify
        self._ttl = ttl
        self._bindings: dict[str, Binding] = {}
        self._samples = {}
        self._updated = None
        self._connected = True
        self._sealed = False
        self._epoch = 0
        self._busy = False

    @property
    def id(self):
        return self._id

    @property
    def name(self):
        return self._name

    @property
    def kind(self):
        return self._kind

    def _bind(self, key: str, binding: Binding):
        if self._sealed:
            raise RuntimeError("Register capabilities before starting the app")
        if not identifier(key) or not text(binding.name) or key in self._bindings or len(self._bindings) >= 32:
            raise ValueError("Invalid or duplicate capability, or more than 32 capabilities")
        if binding.type == "number" and not (number(binding.min) and number(binding.max) and binding.min < binding.max):
            raise ValueError("Provide finite, increasing bounds")
        if binding.unit is not None and not text(binding.unit, 24):
            raise ValueError("Invalid unit")
        if binding.type == "point" and (self.kind != "camera" or not isinstance(binding.frame, str)
                                        or not FRAME.fullmatch(binding.frame) or not binding.setter):
            raise ValueError("A camera needs a scan digest and a handler for lookAt")
        if any(f is not None and not callable(f) for f in (binding.get, binding.setter, binding.ready)):
            raise TypeError("Expected callback")
        if inspect.iscoroutinefunction(binding.ready):
            raise TypeError("Use a synchronous readiness check")
        if binding.setter is not None and self.kind in MOBILE:
            raise ValueError("Use the dedicated movement controller for mobile devices")
        self._bindings[key] = binding

    def power(self, *, get=None, set=None, ready=None):
        self._bind("power", Binding("Power", "boolean", get, set, ready=ready))

    def brightness(self, *, get=None, set=None, ready=None):
        self._bind("brightness", Binding("Brightness", "number", get, set, 0, 100, "%", ready=ready))

    def color(self, *, get=None, set=None, ready=None):
        self._bind("color", Binding("Color", "color", get, set, ready=ready))

    def temperature(self, *, get=None, unit="°C"):
        if unit not in ("°C", "°F", "K"):
            raise ValueError("Choose °C, °F or K")
        self._bind("temperature", Binding("Temperature", "number", get, min=-1e9, max=1e9, unit=unit))

    def reading(self, id, name, *, get=None, type="text", min=None, max=None, unit=None, set=None, ready=None):
        """A custom property. Only bounded numbers and booleans accept a setter."""
        if (id in RESERVED or type not in ("text", "number", "boolean") or (type == "text" and set is not None)
                or (type != "number" and any(v is not None for v in (min, max, unit)))):
            raise ValueError("Invalid custom property")
        self._bind(id, Binding(name, type, get, set, min, max, unit, ready=ready))

    def action(self, name: str, *, id=None, ready=None):
        """Register a no-argument action. Supply a durable ID if the label may change."""
        def register(handler):
            key = id if id is not None else handler.__name__
            if key in RESERVED:
                raise ValueError("Use the corresponding built-in capability")
            self._bind(key, Binding(name, "trigger", setter=handler, ready=ready))
            return handler
        return register

    def navigate(self):
        """Offer the gateway's registered movement controller. Never accepts an app command."""
        if self.kind != "robot":
            raise ValueError("Only a robot can offer navigation")
        self._bind("navigate", Binding("Move here", "destination"))

    def look_at(self, *, frame: str, set: Callable[[Target], object], ready=None):
        self._bind("lookAt", Binding("Look at", "point", setter=set, frame=frame, ready=ready))

    def _changed(self):
        self._epoch += 1
        self._notify()

    def observe(self, id: str, value):
        """Update from an app's own event loop. None explicitly withdraws a reading."""
        binding = self._bindings.get(id)
        if not binding or not binding.property_value:
            raise ValueError("Unknown observation")
        if value is not None and not binding.accepts(value):
            self.observe(id, None)
            raise ValueError("Unexpected observation type or range")
        at = monotonic()
        old = self._samples.get(id)
        self._samples[id] = (at, value)
        self._updated = now_ms()
        # A continuously changing read-only sensor (e.g. power draw) should
        # wake subscribers without invalidating a pending brightness review.
        was_current = old is not None and old[1] is not None and at - old[0] <= self._ttl
        if not old or was_current != (value is not None):
            self._changed()
        elif old[1] != value:
            if binding.setter is None:
                self._notify()
            else:
                self._changed()

    def offline(self):
        self._samples.clear()
        self._connected = False
        self._changed()

    def online(self):
        if not self._connected:
            self._connected = True
            self._changed()

    async def sample(self):
        for key, binding in self._bindings.items():
            if binding.get is None or not self._connected:
                continue
            # A push, disconnect or command during a read supersedes its answer.
            epoch, sample = self._epoch, self._samples.get(key)
            try:
                value = await asyncio.wait_for(invoke(binding.get), min(self._ttl, 5))
            except Exception:
                value = None
            if self._epoch == epoch and self._samples.get(key) is sample:
                self.observe(key, value if binding.accepts(value) else None)

    def describe(self):
        now = monotonic()
        values = {key: value if now - stamp <= self._ttl else None
                  for key, (stamp, value) in self._samples.items()}
        online = self._connected and all(values.get(k) is not None for k, b in self._bindings.items() if b.property_value)
        capabilities = {}
        for key, binding in self._bindings.items():
            writable = bool(online and not self._busy and binding.setter and binding.available())
            capabilities[key] = binding.describe(values.get(key), writable)
        return {"id": self.id, "name": self.name, "kind": self.kind, "online": online,
                "updatedAt": self._updated, "capabilities": capabilities}
