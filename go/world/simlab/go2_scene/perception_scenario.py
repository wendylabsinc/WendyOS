"""Capture two similar shelf boxes before and after the Go2 looks away."""

import argparse
import tempfile
import xml.etree.ElementTree as ET
from pathlib import Path

from perception_capture import capture, write_json


SHELF_PAIR = ("rack_box0", "rack_box2")
THIRD_BOX = "rack_box1"
MOVE_AT_S = 12.0
TIMES = (6.4, 7.2, 7.7, 8.0, 8.2, 8.4, 8.6, 9.0, 9.6, 11.2, 11.8, 12.2,
         12.4, 13.5, 14.6, 14.7, 14.9, 15.2, 15.5, 15.8, 16.3, 17.3)
# Replay operator velocity commands through the actuated walking policy.
LEGS = ((1.0, 0, 0), (4.0, .50, 0), (6.0, 0, .45), (7.5, 0, 0),
        (11.0, 0, -.80), (12.5, 0, 0), (16.0, 0, .80), (18.0, 0, 0))


def shelf_room(scene, directory):
    tree = ET.parse(scene)
    world = tree.getroot().find("worldbody")
    # Identical size and finish on adjacent rack levels. The third box starts
    # on the right and has a distinct finish so it can also be inspected by eye.
    for name, center_z in zip(SHELF_PAIR, (.394, .944)):
        box = world.find(f"geom[@name='{name}']")
        box.attrib.update(pos=f"3.44 1.98 {center_z}", size=".19 .21 .15", rgba=".65 .49 .33 1")
    third = world.find(f"geom[@name='{THIRD_BOX}']")
    world.remove(third)
    mount = ET.SubElement(world, "body", name="scenario_movable_box", mocap="true",
                          pos="4.05 1.98 .394")
    third.attrib.update(pos="0 0 0", size=".19 .21 .15", rgba=".18 .39 .55 1")
    mount.append(third)
    for dependency in ("assets", "policy"):
        (directory / dependency).symlink_to(scene.parent.resolve() / dependency,
                                            target_is_directory=True)
    generated = directory / "scene.xml"
    tree.write(generated, encoding="utf-8", xml_declaration=True)
    return generated


def phase(time_s):
    for end, name in ((7.5, "before"), (11, "turn_away"), (12.5, "hidden"), (16, "return")):
        if time_s < end:
            return name
    return "after"


def capture_scenario(scene, out, scenario, width=640, height=360, truth=False, sensor_seed=None):
    if scenario not in ("revisit", "relocation"):
        raise ValueError("unknown shelf scenario")
    relocation = scenario == "relocation"
    metadata = {"scenario": scenario, "stable_targets": list(SHELF_PAIR),
                "relocated_target": THIRD_BOX if relocation else None,
                "relocation_time_s": None, "frames": {}}
    moved_at = None

    def drive(sim, owner):
        nonlocal moved_at
        _, speed, yaw = next((leg for leg in LEGS if sim.data.time < leg[0] - 1e-8), LEGS[-1])
        sim.command_velocity(speed, 0, yaw, token=owner)
        sim.step()
        if sim.mode not in ("standing", "moving"):
            raise RuntimeError(f"Go2 failed during the shelf revisit: {sim.mode}")
        if relocation and moved_at is None and sim.data.time >= MOVE_AT_S - 1e-8:
            body = sim.model.body("scenario_movable_box").id
            sim.data.mocap_pos[sim.model.body_mocapid[body]] = [3.95, .72, .15]
            moved_at = float(sim.data.time)

    def record_truth(model, data, frame, directory):
        centers = {name: data.geom_xpos[model.geom(name).id].tolist()
                   for name in (*SHELF_PAIR, THIRD_BOX)}
        metadata["relocation_time_s"] = moved_at
        metadata["frames"][frame["id"]] = {"phase": phase(frame["time_s"]),
                                           "time_s": frame["time_s"], "centers_world_m": centers}
        write_json(directory / "truth/scenario.json", metadata)

    with tempfile.TemporaryDirectory(prefix="wendy-shelf-revisit-") as temp:
        prepared = shelf_room(Path(scene), Path(temp))
        return capture(prepared, Path(out), TIMES, width, height, truth, sensor_seed,
                       step_fn=drive, cameras=("go2_front",), on_truth_frame=record_truth)


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--scene", required=True, type=Path, help="prepared Go2 scene.xml")
    p.add_argument("--out", required=True, type=Path)
    p.add_argument("--scenario", required=True, choices=("revisit", "relocation"))
    p.add_argument("--width", type=int, default=640)
    p.add_argument("--height", type=int, default=360)
    p.add_argument("--truth", action="store_true")
    p.add_argument("--sensor-seed", type=int)
    args = p.parse_args()
    frames = capture_scenario(args.scene, args.out, args.scenario, args.width, args.height,
                              args.truth, args.sensor_seed)
    print(f"Captured {len(frames)} frames in {args.out}")


if __name__ == "__main__":
    main()
