"""Explicit simulation profiles; never used to configure a physical robot."""
import importlib
import os

ROBOT = os.environ.get("TWIN_ROBOT", "g1")
if ROBOT not in ("g1", "go2"):
    raise ValueError("TWIN_ROBOT must be g1 or go2")
SPAWN_HEIGHT = {"g1": .793, "go2": .34}[ROBOT]
SEARCH_PROFILE = {
    "g1": dict(half_length=.35, half_width=.35, body_top=1.4,
               walk_speed=.32, turn_speed=.8, min_height=.5, max_height=1.1,
               g1_tracking=True, lateral_speed=.3),
    "go2": dict(half_length=.35, half_width=.155, body_top=.6,
                walk_speed=.2, turn_speed=.4, min_height=.2, max_height=.55),
}[ROBOT]


def module(name):
    return importlib.import_module(f"{ROBOT}_sim.{name}")
