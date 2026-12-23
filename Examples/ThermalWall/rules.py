"""Alert rules: validation, wording, and the engine that decides when one fires.

A rule fires once when its condition has held for its hold time, and rearms
when the condition stops being true. The engine only produces firings; what a
firing causes (an alert, a Wendy Data event) is decided in app.py.
"""

from __future__ import annotations

import math
import operator

ANY_SENSOR = "*"

# API value -> the word used in a rule's sentence.
METRICS = {"max": "maximum", "average": "average", "min": "minimum"}
COMPARISONS = {"above": operator.gt, "below": operator.lt}

MAX_RECIPIENT_CHARS = 120
MAX_SENSOR_ID_CHARS = 256
MAX_HOLD_SECONDS = 86400.0
# Absolute zero, and well past anything a thermal sensor reports.
MIN_THRESHOLD_C = -273.15
MAX_THRESHOLD_C = 5000.0

RULE_FIELDS = ("sensor", "metric", "comparison", "threshold", "hold_seconds", "recipient", "enabled")


class ValidationError(ValueError):
    """Bad input; the message is plain text meant for the person who sent it."""


def _number(payload, key, low, high):
    value = payload.get(key)
    if isinstance(value, bool) or not isinstance(value, (int, float)):
        raise ValidationError(f"{key} must be a number")
    value = float(value)
    if not math.isfinite(value):
        raise ValidationError(f"{key} must be a finite number")
    if value < low or value > high:
        raise ValidationError(f"{key} must be between {low:g} and {high:g}")
    return value


def parse_rule(payload) -> dict:
    """Validate the fields of a rule and return them in canonical form."""
    if not isinstance(payload, dict):
        raise ValidationError("a rule must be a JSON object")
    unknown = sorted(set(payload) - set(RULE_FIELDS))
    if unknown:
        raise ValidationError("unknown field: " + ", ".join(unknown))

    sensor = payload.get("sensor")
    if not isinstance(sensor, str) or not sensor.strip():
        raise ValidationError(f'sensor must be a sensor id, or "{ANY_SENSOR}" for any sensor')
    sensor = sensor.strip()
    if len(sensor) > MAX_SENSOR_ID_CHARS:
        raise ValidationError(f"sensor must be at most {MAX_SENSOR_ID_CHARS} characters")
    if sensor != ANY_SENSOR and not sensor.startswith("/"):
        raise ValidationError(f'sensor must be a sensor id starting with "/", or "{ANY_SENSOR}" for any sensor')

    metric = payload.get("metric")
    if metric not in METRICS:
        raise ValidationError("metric must be one of: " + ", ".join(METRICS))
    comparison = payload.get("comparison")
    if comparison not in COMPARISONS:
        raise ValidationError("comparison must be one of: " + ", ".join(COMPARISONS))

    threshold = _number(payload, "threshold", MIN_THRESHOLD_C, MAX_THRESHOLD_C)
    hold_seconds = _number(payload, "hold_seconds", 0.0, MAX_HOLD_SECONDS)

    recipient = payload.get("recipient")
    if not isinstance(recipient, str) or not recipient.strip():
        raise ValidationError("recipient must name who to alert")
    recipient = " ".join(recipient.split())
    if len(recipient) > MAX_RECIPIENT_CHARS:
        raise ValidationError(f"recipient must be at most {MAX_RECIPIENT_CHARS} characters")

    enabled = payload.get("enabled", True)
    if not isinstance(enabled, bool):
        raise ValidationError("enabled must be true or false")

    return {
        "sensor": sensor,
        "metric": metric,
        "comparison": comparison,
        "threshold": threshold,
        "hold_seconds": hold_seconds,
        "recipient": recipient,
        "enabled": enabled,
    }


def describe(rule: dict, sensor_name: str) -> str:
    """The rule in plain words. sensor_name is ignored for an any-sensor rule."""
    subject = "any sensor" if rule["sensor"] == ANY_SENSOR else sensor_name
    hold = f" for {rule['hold_seconds']:g} s" if rule["hold_seconds"] > 0 else ""
    return (
        f"If the {METRICS[rule['metric']]} of {subject} is {rule['comparison']} "
        f"{rule['threshold']:.1f} °C{hold}, alert {rule['recipient']}"
    )


class Firing:
    """A rule's condition has just held for its hold time on one sensor."""

    __slots__ = ("rule", "sensor", "value")

    def __init__(self, rule: dict, sensor, value: float):
        self.rule = rule
        self.sensor = sensor
        self.value = value


class RuleEngine:
    """Tracks, per rule and sensor, how long the condition has held.

    A sensor that is stale or has no decoded numbers is left exactly as it
    was: it cannot fire a rule and it cannot rearm one. Only a pending hold
    is dropped, because a hold that was not observed did not happen.
    """

    def __init__(self):
        # (rule id, sensor id) -> [time the condition became true or None, fired]
        self._state = {}

    def forget_rule(self, rule_id: str) -> None:
        """Start a rule from scratch: after an edit, a disable or a delete."""
        for key in [key for key in self._state if key[0] == rule_id]:
            del self._state[key]

    def firing(self):
        """The (rule id, sensor id) pairs that have fired and not yet rearmed."""
        return {key for key, (_, fired) in self._state.items() if fired}

    def evaluate(self, rules, sensors, now: float):
        """Advance every rule by one step and return the new firings."""
        firings = []
        for rule in rules:
            if not rule["enabled"]:
                self.forget_rule(rule["id"])
                continue
            compare = COMPARISONS[rule["comparison"]]
            for sensor in sensors:
                if rule["sensor"] != ANY_SENSOR and rule["sensor"] != sensor.id:
                    continue
                key = (rule["id"], sensor.id)
                state = self._state.get(key)
                if not sensor.usable:
                    if state is not None and not state[1]:
                        state[0] = None
                    continue
                value = sensor.stats[rule["metric"]]
                if not compare(value, rule["threshold"]):
                    self._state.pop(key, None)  # the condition ended: rearm
                    continue
                if state is None:
                    state = self._state[key] = [None, False]
                if state[0] is None:
                    state[0] = now
                if not state[1] and now - state[0] >= rule["hold_seconds"]:
                    state[1] = True
                    firings.append(Firing(rule, sensor, value))
        return firings
