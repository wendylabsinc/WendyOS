"""Deterministic simulation geometry changes, separate from the reference map."""
from contextlib import contextmanager
from copy import deepcopy
import hashlib
import json
import math
import random

DEFAULTS = dict(desk_height_delta_m=0.0, desk_translation_m=0.0, desk_yaw_deg=0.0,
                furniture_fraction=1.0, furniture_translation_m=0.0,
                furniture_remove_fraction=0.0, clutter_count=0, clutter_size_m=0.3)
LIMITS = dict(desk_height_delta_m=(-0.5, 1.0), desk_translation_m=(0, 3),
              desk_yaw_deg=(-180, 180), furniture_fraction=(0, 1),
              furniture_translation_m=(0, 3), furniture_remove_fraction=(0, 1),
              clutter_count=(0, 20), clutter_size_m=(0.1, 1.5))
FURNITURE = {"Table", "Desk", "Chair", "Sofa", "Storage", "Counter", "Bed"}


def validate(value):
    if not isinstance(value, dict) or set(value) - DEFAULTS.keys():
        raise ValueError("Unknown environment knob")
    result = {**DEFAULTS, **value}
    for key, number in result.items():
        lo, hi = LIMITS[key]
        if type(number) not in (int, float) or not math.isfinite(number) or not lo <= number <= hi:
            raise ValueError(f"{key} must be finite and between {lo} and {hi}")
    if type(result["clutter_count"]) is not int:
        raise ValueError("clutter_count must be an integer")
    return result


def changed_room(room, knobs, seed):
    knobs = validate(knobs)
    result = deepcopy(room)
    rng = random.Random(seed)
    boxes = result["boxes"]
    desks = [b for b in boxes if b.get("category") in {"Table", "Desk"}]
    furniture = [b for b in boxes if b.get("category") in FURNITURE]
    if any(knobs[k] for k in ("desk_height_delta_m", "desk_translation_m", "desk_yaw_deg")) and not desks:
        raise ValueError("Scenario requires a Desk or Table in the imported room")
    if (knobs["furniture_translation_m"] or knobs["furniture_remove_fraction"]) and not furniture:
        raise ValueError("Scenario requires furniture in the imported room")
    changes = []
    for box in desks:
        before = deepcopy(box)
        delta = knobs["desk_height_delta_m"]
        # Imported furniture is a solid box. Change its top, keeping its base fixed.
        if 2 * box["size"][2] + delta <= 0.02:
            raise ValueError("Desk height change would collapse its collision box")
        box["size"][2] += delta / 2
        box["z"] += delta / 2
        angle = rng.uniform(-math.pi, math.pi)
        box["x"] += knobs["desk_translation_m"] * math.cos(angle)
        box["y"] += knobs["desk_translation_m"] * math.sin(angle)
        box["a"] += math.radians(knobs["desk_yaw_deg"])
        if box != before:
            changes.append(dict(kind="desk", before=before, after=deepcopy(box)))
    selected = rng.sample(furniture, math.ceil(len(furniture) * knobs["furniture_fraction"]))
    removed = rng.sample(selected, math.ceil(len(selected) * knobs["furniture_remove_fraction"]))
    for box in selected:
        before = deepcopy(box)
        if box in removed:
            boxes.remove(box)
            changes.append(dict(kind="removed", before=before, after=None))
        elif knobs["furniture_translation_m"]:
            angle = rng.uniform(-math.pi, math.pi)
            box["x"] += knobs["furniture_translation_m"] * math.cos(angle)
            box["y"] += knobs["furniture_translation_m"] * math.sin(angle)
            changes.append(dict(kind="moved", before=before, after=deepcopy(box)))
    if knobs["clutter_count"] > len(room["cells"]):
        raise ValueError("Not enough distinct floor cells for clutter")
    for index, cell in enumerate(rng.sample(room["cells"], knobs["clutter_count"])):
        half = knobs["clutter_size_m"] / 2
        box = dict(name=f"benchmark_clutter_{index}", category="Clutter", x=cell[0]*room["step"],
                   y=cell[1]*room["step"], z=half, size=[half]*3, a=0)
        boxes.append(box)
        changes.append(dict(kind="added", before=None, after=deepcopy(box)))
    digest = hashlib.sha256(json.dumps(boxes, sort_keys=True).encode()).hexdigest()
    return result, dict(knobs=knobs, seed=seed, changes=changes, world_sha256=digest,
                        reference_map="unchanged", geometry_model="solid imported boxes")


def scene(room, robot):
    return dict(version=1, profile=robot, geoms=[dict(
        name=f"surface_{i}", type="box", size=b["size"], position=[b["x"], b["y"], b["z"]],
        quaternion=[math.cos(b["a"]/2), 0, 0, math.sin(b["a"]/2)])
        for i, b in enumerate(room["boxes"])])


@contextmanager
def environment(bench, record, config):
    knobs = config.get("environment", {})
    if not knobs:
        yield
        return
    from robot_profile import ROBOT, module
    if ROBOT == "go2":
        from go2_room_robot import RoomRobot
    else:
        from room_robot import RoomRobot
    changed, manifest = changed_room(bench.room, knobs, config["seed"])
    record["environment"] = manifest
    sim = RoomRobot(scene(changed, ROBOT))
    display = module("scene").BrowserScene(sim.model)
    rt = bench.runtime
    original = None
    try:
        with bench.lock, rt.observation_lock, rt.lock:
            if bench.cancel.is_set() or rt.sim.owner is not None or bench.recording:
                raise ValueError("Release control and finish recording before environment trials")
            original = rt.sim, rt.visual_model, rt.scene, getattr(rt, "sensor_noise", None)
            sim.epoch = rt.sim.epoch + 1
            rt.ros_commands.revoke()
            rt.sim, rt.visual_model, rt.scene = sim, sim.model, display
            rt.observation_generation += 1
            rt.camera_frame = rt.camera_jpeg = rt.pending_command = None
        yield
    finally:
        if original is not None:
            with rt.observation_lock, rt.lock:
                if sim.owner is not None:
                    sim.release(sim.owner)
                rt.ros_commands.revoke()
                rt.sim, rt.visual_model, rt.scene, rt.sensor_noise = original
                rt.sim.reset()
                rt.sim.epoch = max(rt.sim.epoch, sim.epoch + 1)
                bench.restore()
                rt.observation_generation += 1
                rt.camera_frame = rt.camera_jpeg = rt.pending_command = None
