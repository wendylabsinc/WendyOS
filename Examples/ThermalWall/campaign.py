"""Writes a Wendy Data campaign for the sensors the wall sees right now.

The static campaign.yaml beside this file cannot name the thermal topics,
because their names come from how the boards were paired. The running app
knows them, so it can write the file. Every key written here is one the
agent's campaign parser accepts (go/internal/agent/data/campaign.go).
"""

from __future__ import annotations

import json
import re

DEFAULT_NAME = "thermal-wall-alerts"
MAX_BUFFER_SECONDS = 300.0  # capture.buffer accepts 0s through 5m
MAX_AFTER_SECONDS = 86400.0  # capture.after_trigger accepts up to 24h
PLAIN = re.compile(r"^[A-Za-z0-9_][A-Za-z0-9_./-]*$")
NUMBER = re.compile(r"^[0-9._+-]+([eE][0-9+-]+)?$|^0[xXoO]")
YAML_WORDS = frozenset({"null", "true", "false", "yes", "no", "on", "off", "y", "n"})


class CampaignError(ValueError):
    """The campaign cannot be written; the message says why."""


def duration(seconds: float) -> str:
    """Seconds as a Go duration: 5s, or 2500ms when not whole."""
    if float(seconds).is_integer():
        return f"{int(seconds)}s"
    return f"{int(round(seconds * 1000))}ms"


def scalar(text: str) -> str:
    """A YAML scalar: plain when that is safe, double-quoted otherwise."""
    plain = PLAIN.match(text) or (text.startswith("/") and PLAIN.match(text[1:]))
    # A bare word YAML reads as something other than text is quoted too.
    if plain and text.lower() not in YAML_WORDS and not NUMBER.match(text):
        return text
    return json.dumps(text, ensure_ascii=False)


def render(topics, event_name, buffer_seconds=5.0, after_seconds=5.0, name=DEFAULT_NAME, simulated=False) -> str:
    topics = list(topics)
    if not topics:
        raise CampaignError("the wall sees no temperature sensor yet, and a campaign needs at least one source")
    if not 0 <= buffer_seconds <= MAX_BUFFER_SECONDS:
        raise CampaignError(f"buffer must be between 0 and {MAX_BUFFER_SECONDS:g} seconds")
    if not 0 < after_seconds <= MAX_AFTER_SECONDS:
        raise CampaignError(f"after must be more than 0 and at most {MAX_AFTER_SECONDS:g} seconds")

    lines = [
        "# Wendy Data campaign written by the Thermal Wall dashboard for the sensors",
        "# it saw at that moment. Deploy with:",
        "#",
        "#   wendy data campaign deploy campaign.yaml --device <selector>",
        "#",
        "# The campaign only captures. The app's rule engine decides when: a fired",
        "# rule emits the event named under capture.triggers.",
    ]
    if simulated:
        lines += [
            "#",
            "# Written in simulated mode: these topics exist only in the simulator.",
            "# A device will warn that nothing publishes them.",
        ]
    lines += ["version: 1", "", f"name: {scalar(name)}", "", "sources:"]
    lines += [f"  - ros2: {scalar(topic)}" for topic in topics]
    lines += [
        "",
        "capture:",
        "  # Seconds kept from before the trigger. The app's events are always",
        "  # covered; the thermal topics are covered on an agent with sensor",
        "  # pre-roll, and start at the trigger on an older one.",
        f"  buffer: {duration(buffer_seconds)}",
        "  # Seconds recorded after the trigger.",
        f"  after_trigger: {duration(after_seconds)}",
        "  triggers:",
        f"    - event: {scalar(event_name)}",
        "",
        "upload:",
        "  when: manual",
        "",
        "export:",
        "  annotation: cvat",
        "",
    ]
    return "\n".join(lines)
