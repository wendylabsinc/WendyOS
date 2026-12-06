"""Prepare and score the deployed Go2 approach test on the MuJoCo host."""

import math
import tempfile
import xml.etree.ElementTree as ET
from contextlib import contextmanager
from pathlib import Path

from ..qwen_proximity import ProximityTarget


@contextmanager
def approach_scene(scene_path, layout):
    """Yield a prepared room, preserving the source scene for the next trial."""
    source = Path(scene_path).expanduser().resolve(strict=True)
    if layout == "original":
        yield source
        return
    if layout != "moved":
        raise ValueError(f"unknown approach layout {layout!r}")

    tree = ET.parse(source)
    for name in ("case2", "caseband2"):
        geom = tree.find(f"worldbody/geom[@name='{name}']")
        if geom is None:
            raise ValueError(f"approach layout requires room geom {name!r}")
        _, _, z = geom.attrib["pos"].split()
        geom.set("pos", f"3.1 0.95 {z}")

    # Compile the new static collision geometry with the original room's
    # meshes and walking policy. Both paths are relative to scene.xml.
    with tempfile.TemporaryDirectory(prefix="wendy-approach-room-") as temporary:
        directory = Path(temporary)
        for name in ("assets", "policy"):
            (directory / name).symlink_to(source.parent / name, target_is_directory=True)
        moved = directory / "scene.xml"
        tree.write(moved, encoding="utf-8", xml_declaration=True)
        yield moved


class ApproachOracle:
    """Collect collision evidence at physics rate and score the final robot pose."""

    def __init__(self, sim):
        self.sim = sim
        self.target = ProximityTarget(sim.model, "case2")
        self.robot_geoms = set(self.target.robot)
        self.target_geoms = set(self.target.parts)
        self.initial_clearance = self.target.distance_m(sim.data)
        self.last_time = float(sim.data.time)
        self.first_contact_s = self.last_time if self.initial_clearance == 0 else None
        self.settled_since = None

    def observe_step(self):
        data = self.sim.data
        now = float(data.time)
        if not math.isclose(now - self.last_time, self.sim.model.opt.timestep, abs_tol=1e-9):
            raise ValueError("observe every physics step to score target contact and stopping")

        # mj_step leaves the contact list used to integrate the preceding step.
        if self.first_contact_s is None:
            for contact in data.contact:
                a, b = contact.geom
                if contact.dist <= 0 and (
                    (a in self.robot_geoms and b in self.target_geoms)
                    or (b in self.robot_geoms and a in self.target_geoms)
                ):
                    self.first_contact_s = self.last_time
                    break
        self.last_time = now
        if (self.sim.mode == "standing" and math.hypot(*data.qvel[:3]) <= .05
                and math.hypot(*data.qvel[3:6]) <= .10):
            if self.settled_since is None:
                self.settled_since = now
        else:
            self.settled_since = None

    def report(self):
        data = self.sim.data
        if float(data.time) != self.last_time:
            raise ValueError("observe the final physics step before scoring")
        final = self.target.distance_m(data)
        # Score the integrated pose as well as contacts from each preceding step.
        if final == 0 and self.first_contact_s is None:
            self.first_contact_s = self.last_time
        settled_s = 0. if self.settled_since is None else self.last_time - self.settled_since
        stopped = settled_s >= .25
        threshold_m = .85
        return {
            "passed": self.initial_clearance > threshold_m >= final
                      and self.first_contact_s is None and stopped,
            "target": "case2",
            "initial_clearance_m": self.initial_clearance,
            "final_clearance_m": final,
            "threshold_m": threshold_m,
            "touched_target": self.first_contact_s is not None,
            "first_target_contact_s": self.first_contact_s,
            "linear_speed_mps": math.hypot(*data.qvel[:3]),
            "angular_speed_radps": math.hypot(*data.qvel[3:6]),
            "settled_s": settled_s,
            "stopped": stopped,
        }
