"""Exercise Wendy's Go2 remote with a local vision model and a MuJoCo scene."""
import argparse
import base64
import hashlib
import io
import json
import math
import signal
import sys
import tempfile
import time
from collections import Counter
from contextlib import ExitStack, contextmanager
from http.server import ThreadingHTTPServer
from pathlib import Path
from threading import Thread
from urllib.request import Request, urlopen

ACTIONS = {"forward": "w", "backward": "s", "strafe_left": "a", "strafe_right": "d",
           "turn_left": "q", "turn_right": "e", "stop": None}
DEFAULT_GOAL = "Turn once toward the tall shelving unit visible in the room, then stop."
MODEL = "qwen3-vl:4b-instruct"
SCHEMA = {"type": "object", "properties": {
    "action": {"type": "string", "enum": list(ACTIONS)},
    "observation": {"type": "string"}},
    "required": ["action", "observation"], "additionalProperties": False}


def post(url, payload, timeout=5):
    request = Request(url, json.dumps(payload).encode(), {"Content-Type": "application/json"})
    with urlopen(request, timeout=timeout) as response:
        return json.load(response)


def choose(model, goal, history, jpeg):
    prompt = (f"Operate the simulated quadruped using its current front camera. Goal: {goal}\n"
              f"Actions already completed for this goal: {json.dumps(history)}. "
              f"Executed counts by action: {json.dumps(dict(Counter(history)))}. "
              "Choose exactly one action for this frame. turn_left/turn_right rotate the camera; "
              "strafe_left/strafe_right move sideways. One action is a short pulse. "
              "Choose stop if finished, uncertain, or the requested motion is obstructed. "
              "Describe the relevant visual evidence briefly in observation.")
    result = post("http://127.0.0.1:11434/api/chat", {
        "model": model, "stream": False, "think": False, "format": SCHEMA,
        "messages": [{"role": "user", "content": prompt,
                      "images": [base64.b64encode(jpeg).decode("ascii")]}],
        "options": {"temperature": 0, "seed": 7, "num_ctx": 4096, "num_predict": 180}}, 90)
    if result.get("done") is not True or result.get("model") != model:
        raise ValueError("incomplete or unexpected model response")
    def unique_fields(pairs):
        fields = dict(pairs)
        if len(fields) != len(pairs):
            raise ValueError("duplicate field in model response")
        return fields
    decision = json.loads(result["message"]["content"], object_pairs_hook=unique_fields)
    if (not isinstance(decision, dict) or set(decision) != {"action", "observation"} or
            not isinstance(decision["action"], str) or decision["action"] not in ACTIONS or
            not isinstance(decision["observation"], str)):
        raise ValueError("model returned an invalid remote action")
    return decision


@contextmanager
def remote(control, handler_for):
    with ThreadingHTTPServer(("127.0.0.1", 0), handler_for(control)) as server:
        thread = Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            yield f"http://127.0.0.1:{server.server_port}/api/"
        finally:
            server.shutdown()
            thread.join()
            control.stop()


def pulse(remote_url, control, action, advance):
    # Virtual time advances only during physics steps. Release the lease and
    # settle before waiting for the next inference, so latency cannot extend a pulse.
    lease = post(remote_url + "enable", {})["session"]
    seq = 0
    key = ACTIONS[action]
    drive = {}
    try:
        for tick in range(20 if key else 1):
            seq += 1
            drive = post(remote_url + "drive", {"session": lease, "sequence": seq,
                         "keys": [key] if key else [], "speed": .55, "turn_speed": .6})
            control.tick()
            advance(25)  # 50 ms at the Go2's 2 ms physics timestep
    finally:
        post(remote_url + "release", {"session": lease, "sequence": seq + 1})
    advance(350)
    return drive["velocity"]


def pose(sim):
    m = sim.data.xmat[sim.body_id].reshape(3, 3)
    return [float(sim.data.qpos[0]), float(sim.data.qpos[1]), math.atan2(m[1, 0], m[0, 0])]


def motion(before, after):
    x, y = after[0] - before[0], after[1] - before[1]
    yaw = math.remainder(after[2] - before[2], 2 * math.pi)
    return {"forward_m": x * math.cos(before[2]) + y * math.sin(before[2]),
            "left_m": -x * math.sin(before[2]) + y * math.cos(before[2]),
            "yaw_deg": math.degrees(yaw)}


def moved_as_requested(action, delta):
    if not all(math.isfinite(v) for v in delta.values()):
        return False
    field, sign = {
        "turn_left": ("yaw_deg", 1), "turn_right": ("yaw_deg", -1),
        "forward": ("forward_m", 1), "backward": ("forward_m", -1),
        "strafe_left": ("left_m", 1), "strafe_right": ("left_m", -1),
        "stop": ("forward_m", 0)}[action]
    if action == "stop":
        return math.hypot(delta["forward_m"], delta["left_m"]) < .05 and abs(delta["yaw_deg"]) < 3
    return sign * delta[field] > (3 if field == "yaw_deg" else .04)


def proximity_expectation(target, metres):
    limit = float(metres)
    if not math.isfinite(limit) or limit < 0:
        raise ValueError("proximity limit must be finite and nonnegative")
    return target, limit


def run(scene, teleop_dir, out, model, goal, expected, limit, near=None, entities=None):
    import mujoco
    import numpy as np
    from go2_sim.simulation import Simulation
    from PIL import Image
    from qwen_report import write_report
    sys.path.insert(0, str(teleop_dir))
    from teleop import TeleopControl, handler_for

    model3d = mujoco.MjModel.from_xml_path(str(scene))
    target = None
    if near is not None:
        from qwen_proximity import ProximityTarget
        target = ProximityTarget(model3d, near[0])
    sim = None
    def clock():
        return float(sim.data.time) if sim is not None else 0.
    sim = Simulation(asset_dir=scene.parent, model=model3d, monotonic=clock)
    owner = sim.arm()
    steps = []
    report = {"model": model, "goal": goal, "expected": expected, "engine": mujoco.__version__,
              "camera": "go2_front", "scene_sha256": hashlib.sha256(scene.read_bytes()).hexdigest(),
              "transport": "Wendy teleop HTTP to in-process MuJoCo velocity sink", "steps": steps,
              "passed": False}
    if target:
        report["proximity"] = {"target": near[0], "geoms": target.geom_names, "max_m": near[1]}
    def save():
        (out / "report.json").write_text(json.dumps(report, indent=2, allow_nan=False) + "\n")
    save()
    trial = {"schema": "wendy.mujoco.teleop-replay.v1", "scene_sha256": report["scene_sha256"],
             "sample_hz": 25, "actions": [], "frames": [],
             "bodies": [model3d.body(i).name for i in range(model3d.nbody)]}
    kin = mujoco.MjData(model3d)
    ticks = 0
    def measure():
        distance = target.distance_m(sim.data)
        score = report["proximity"]
        score["closest_m"] = min(score.get("closest_m", distance), distance)
        return distance

    def record():
        kin.qpos[:] = sim.data.qpos
        mujoco.mj_kinematics(model3d, kin)
        poses = np.column_stack((kin.xpos, kin.xquat[:, [1, 2, 3, 0]]))
        trial["frames"].append({"t": round(sim.data.time, 5), "poses": poses.round(6).tolist()})
        if target and "initial_m" in report["proximity"]:
            measure()
    def advance(count):
        nonlocal ticks
        for _ in range(count):
            sim.step()
            ticks += 1
            if ticks % 20 == 0:
                record()
    record()
    control = TeleopControl(lambda x, y, w: sim.command_velocity(x, y, w, token=owner), clock=clock)
    try:
        advance(600)
        if target:
            report["proximity"]["initial_m"] = measure()
        with ExitStack() as stack:
            api = stack.enter_context(remote(control, handler_for))
            renderer = stack.enter_context(mujoco.Renderer(model3d, height=384, width=512))
            nodes = None
            if entities is not None:
                from go2_scene.entities import entity_session
                report["entity_session"] = "entities/session.json"
                nodes = stack.enter_context(entity_session(entities, out / "entities", model3d, sim.data, renderer))
            def capture(index):
                renderer.update_scene(sim.data, camera=report["camera"])
                buf = io.BytesIO()
                Image.fromarray(renderer.render()).save(buf, format="JPEG", quality=92)
                name = f"frame-{index:02}.jpg"
                (out / name).write_bytes(buf.getvalue())
                return name, buf.getvalue()

            for index in range(limit):
                name, image = capture(index)
                before = pose(sim)
                start = time.monotonic()
                decision = choose(model, goal, [s["action"] for s in steps], image)
                latency = time.monotonic() - start
                action = decision["action"]
                start_s = round(sim.data.time, 5)
                command = pulse(api, control, action, advance)
                trial["actions"].append({"action": action, "start_s": start_s,
                                         "end_s": round(sim.data.time - .7, 5)})
                delta = motion(before, pose(sim))
                steps.append(dict(decision, frame=name, latency_s=round(latency, 3),
                                  command=command, motion=delta, motion_ok=moved_as_requested(action, delta)))
                if target:
                    steps[-1]["proximity_m"] = measure()
                if nodes:
                    nodes.publish(sim.data)
                save()
                print(f"{index+1}. {action}: {decision['observation']}  "
                      f"(forward {delta['forward_m']:+.2f} m, yaw {delta['yaw_deg']:+.1f}°)", flush=True)
                if action == "stop":
                    break
            report["final_frame"], _ = capture(len(steps))
            actions = [s["action"] for s in steps]
            report["checks"] = {"model_stopped": actions[-1:] == ["stop"],
                                "motion_matches_actions": all(s["motion_ok"] for s in steps),
                                "remote_released": not control.status()["enabled"],
                                "command_zero": all(v == 0 for v in sim.command)}
            if expected is not None:
                report["checks"]["expected_actions"] = actions == expected
            if target:
                score = report["proximity"]
                score["final_m"] = measure()
                score["passed"] = score["final_m"] <= score["max_m"]
                report["checks"]["final_proximity"] = score["passed"]
                print(f"{near[0]} clearance: {score['final_m']:.3f} m (limit {near[1]:g} m)", flush=True)
            report["passed"] = all(report["checks"].values())
    except Exception as error:
        report["passed"] = False
        report["error"] = str(error)
        raise
    finally:
        sim.release(owner)
        save()
        (out / "trial.json").write_text(json.dumps(trial, separators=(",", ":"), allow_nan=False))
        write_report(report, out)
    return report["passed"]


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--scene", type=Path, required=True, help="Go2 MJCF beside its policy directory")
    parser.add_argument("--goal", help="instruction to Qwen; the default is a scored turn toward the shelving unit")
    parser.add_argument("--expect", help="exact comma-separated action sequence used for scoring only")
    parser.add_argument("--expect-near", metavar=("OBJECT", "METRES"), nargs=2,
                        help="require final Go2 surface clearance at or below METRES")
    parser.add_argument("--list-targets", action="store_true", help="list named proximity targets and exit")
    parser.add_argument("--entities", type=Path, help="entity runtime configuration to boot during the trial")
    parser.add_argument("--model", default=MODEL)
    parser.add_argument("--max-actions", type=int, choices=range(1, 13), default=4)
    parser.add_argument("--out", type=Path, help="new trial directory; defaults to a temporary directory")
    args = parser.parse_args()
    if args.entities:
        signal.signal(signal.SIGTERM, signal.default_int_handler)
    try:
        near = proximity_expectation(*args.expect_near) if args.expect_near else None
    except ValueError as exc:
        parser.error(str(exc))
    expected = args.expect.split(",") if args.expect is not None else (None if args.goal or near else ["turn_left", "stop"])
    if expected is not None and any(a not in ACTIONS for a in expected):
        parser.error("unknown expected action")
    scene = args.scene.expanduser().resolve()
    if args.list_targets:
        import mujoco
        from qwen_proximity import available_targets
        print("\n".join(available_targets(mujoco.MjModel.from_xml_path(str(scene)))))
        return 0
    # The Downloads bundle includes the same simulator and remote used by the repo.
    local_remote = Path(__file__).resolve().parent / "teleop"
    runtime = scene.parent if local_remote.is_dir() else Path(__file__).resolve().parents[2] / "simulator/go2"
    teleop_dir = local_remote if local_remote.is_dir() else runtime / "examples/teleop"
    sys.path.insert(0, str(runtime))
    out = args.out.expanduser().resolve() if args.out else Path(tempfile.mkdtemp(prefix="wendy-go2-qwen-"))
    if args.out:
        out.mkdir(parents=True, exist_ok=False)
    print(f"Trial files: {out}", flush=True)
    goal = args.goal or (f"Approach the {near[0].replace('-', ' ')}, then stop." if near else DEFAULT_GOAL)
    ok = run(scene, teleop_dir, out, args.model, goal, expected, args.max_actions, near, args.entities)
    result = "PASS" if ok else "FAIL"
    if expected is None and near is None:
        result += " (motion and remote checks only; goal unscored)"
    print(result, flush=True)
    return 0 if ok else 1


if __name__ == "__main__":
    raise SystemExit(main())
