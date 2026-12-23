"""Deploy the Go2 approach app to a fresh scene and score its final clearance."""

import argparse
import hashlib
import json
import os
import shutil
import signal
import subprocess
import sys
import tempfile
import time
import traceback
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack
from pathlib import Path

from .approach_inference import host_ollama
from .approach_oracle import ApproachOracle, approach_scene
from .approach_report import write_index, write_report
from .entities import entity_session, write_json

REPO = Path(__file__).resolve().parents[4]
APP = REPO / "Examples/MuJoCoSceneApps/approach"
MODEL = "qwen3-vl:4b-instruct"

# Read the loopback-only app service in the node's own network namespace.
APP_REQUEST = """
import sys, urllib.request
data = sys.argv[2].encode() if len(sys.argv) == 3 else None
req = urllib.request.Request("http://127.0.0.1:18081/" + sys.argv[1], data,
                             {"Content-Type": "application/json"})
with urllib.request.urlopen(req, timeout=3) as response:
    print(response.read().decode())
"""


def app_request(node, path, body=None):
    command = ["docker", "exec", node, "python3", "-c", APP_REQUEST, path]
    if body is not None:
        command.append(json.dumps(body))
    # A status read is safe to repeat. A lost start response could already
    # have started the controller, so send that request only once.
    attempts = 3 if path == "status" else 1
    for attempt in range(attempts):
        try:
            result = subprocess.run(command, stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=6)
            if result.returncode:
                raise RuntimeError(result.stderr.strip() or f"docker exec exited {result.returncode}")
            return json.loads(result.stdout)
        except (OSError, ValueError, RuntimeError, subprocess.TimeoutExpired) as exc:
            if attempt + 1 == attempts:
                raise RuntimeError(f"could not read app /{path} in node {node}") from exc
            time.sleep(.2)


def deploy(cli, node, session, log_path):
    env = dict(os.environ, WENDY_SCENE_SESSION=str(session / "session.json"),
               WENDY_CONFIG_DIR=str(session / ".cli"))
    with log_path.open("w") as log:
        result = subprocess.run([cli, "run", "--device", "scene:go2", "--detach", "--yes"],
                                cwd=APP, env=env, stdout=log, stderr=subprocess.STDOUT, timeout=900)
    if result.returncode:
        raise RuntimeError(f"wendy run exited {result.returncode}; see {log_path}")
    deadline = time.monotonic() + 25
    while True:
        try:
            if app_request(node, "status")["state"] != "idle":
                raise ValueError("deployed app already running a trial")
            return
        except RuntimeError:
            if time.monotonic() >= deadline:
                raise
            time.sleep(.2)


def model_chose_steps(calls, steps, model):
    if not steps or len(calls) != 2 * len(steps):
        return False
    for index, step in enumerate(steps):
        grounding, decision = calls[2*index:2*index+2]
        if any(call.get("done") is not True or call.get("model") != model for call in (grounding, decision)):
            return False
        if grounding["frame_sha256"] != step["frame_sha256"] or decision["frame_sha256"] is not None:
            return False
        try:
            if (json.loads(grounding["content"])["box"] != step["box"]
                    or json.loads(decision["content"])["action"] != step["action"]):
                return False
        except (TypeError, ValueError, KeyError):
            return False
    return True


def simulate(sim, owner, nodes, node, report, oracle, directory, frames, model, target=None):
    source = directory / "entities/go2/input"
    poses, times = {}, {}

    def publish():
        nodes.publish(sim.data)
        receipt = json.loads((source / "observation.json").read_text())
        sequence = receipt["sequence"]
        path = frames / f"{sequence}.jpg"
        os.link(source / "frame.jpg", path)
        times[sequence] = float(sim.data.time)
        if target is not None:
            poses[float(sim.data.time)] = sim.data.qpos.copy()
        return sequence, receipt["frame_sha256"]

    sequence, digest = publish()
    sequences = {sequence: digest}
    start = {"policy": report["policy"]}
    if report["policy"] == "qwen":
        start["model"] = model
    if target is not None:
        start["target"] = target
    run_id = app_request(node, "start", start)["run_id"]
    report["app_run_id"] = run_id
    stop_time = None
    state = {}
    poll_at = 0.
    next_frame = sim.data.time + .2
    # Clock the simulation against the app's real teleop lease and heartbeat.
    started = time.monotonic()
    previous_wall = started
    until = sim.data.time
    with ThreadPoolExecutor(max_workers=1) as executor:
        pending = None
        while stop_time is None or sim.data.time < stop_time + 1.2:
            wall = time.monotonic()
            if wall - started >= 300:
                raise TimeoutError("approach app exceeded the five-minute trial deadline")
            # After a slow render or host sleep, don't replay missed wall time
            # using a command that has only just arrived.
            until += min(.04, wall - previous_wall)
            previous_wall = wall
            while sim.data.time < until:
                nodes.remote.step(sim, owner)
                oracle.observe_step()
            if sim.data.time >= next_frame:
                seq, digest = publish()
                sequences[seq] = digest
                next_frame = sim.data.time + .2
            if pending is not None and pending.done():
                state = pending.result()
                pending = None
                if state["run_id"] != run_id:
                    raise ValueError("the app returned a different trial ID")
                for step in state["steps"][len(report["steps"]):]:
                    print(f"  {step['sequence']:4d}  {step['action']}  {step['observation']}", flush=True)
                    record = dict(step)
                    if sequences.get(step["sequence"]) == step["frame_sha256"]:
                        name = f"frame-{len(report['steps']):02}.jpg"
                        shutil.copyfile(frames / f"{step['sequence']}.jpg", directory / name)
                        record.update(frame=name, time_s=times[step["sequence"]])
                    report["steps"].append(record)
                if state["state"] in ("stopped", "failed"):
                    stop_time = sim.data.time
                    if state.get("error"):
                        report["error"] = state["error"]
            if pending is None and stop_time is None and wall >= poll_at:
                pending = executor.submit(app_request, node, "status")
                poll_at = wall + .4
            time.sleep(.005)
    publish()
    report["final_frame"] = f"frame-{len(report['steps']):02}.jpg"
    shutil.copyfile(source / "frame.jpg", directory / report["final_frame"])
    if target is not None:
        import numpy as np
        np.savez_compressed(directory / "trajectory.npz", times=list(poses), qpos=list(poses.values()))
    report["remote"] = nodes.remote.status()
    report["physical"] = oracle.report()
    steps = report["steps"]
    seqs = [step["sequence"] for step in steps]
    remote = report["remote"]
    report["checks"] = {
        "physical_approach": report["physical"]["passed"],
        "app_stopped": state["state"] == "stopped" and bool(steps) and steps[-1]["action"] == "stop",
        "published_camera_frames": bool(seqs) and seqs == sorted(set(seqs)) and all("frame" in s for s in steps),
        "remote_released": bool(steps) and remote["enabled"] is False
                           and remote["released_count"] == len(steps) and remote["reason"] == "Controls disabled",
        "stop_command": remote["zero_drive_count"] > 0 and remote["velocity"] == [0, 0, 0]
                        and all(v == 0 for v in sim.command),
    }


def trial(cli, scene, config, directory, policy, layout, model, *, target=None, initial_yaw_deg=0):
    import mujoco
    from .capture import make_sim

    directory.mkdir()
    report = {"policy": policy, "layout": layout, "camera": "go2_front", "engine": mujoco.__version__,
              "model": model if policy == "qwen" else "scripted", "steps": [], "passed": False}
    try:
        with ExitStack() as stack:
            scene = stack.enter_context(approach_scene(scene, layout))
            report["scene_sha256"] = hashlib.sha256(scene.read_bytes()).hexdigest()
            sim, owner = make_sim(scene)
            if initial_yaw_deg:
                import math
                angle = math.radians(initial_yaw_deg) / 2
                sim.data.qpos[3:7] = [math.cos(angle), 0, 0, math.sin(angle)]
                mujoco.mj_forward(sim.model, sim.data)
            if target is not None:
                report.update(recalled_target=target, initial_yaw_deg=initial_yaw_deg)
            stack.callback(lambda: sim.release(owner) if sim.owner == owner else None)
            for _ in range(round(1.2 / sim.model.opt.timestep)):
                sim.step()
            oracle = ApproachOracle(sim)
            renderer = stack.enter_context(mujoco.Renderer(sim.model, height=240, width=320))
            session = directory / "entities"
            nodes = stack.enter_context(entity_session(config, session, sim.model, sim.data, renderer, remote=True))
            receipt = json.loads((session / "session.json").read_text())
            node = receipt["entities"]["go2"]["container"]
            deploy(cli, node, session, directory / "deploy.log")
            calls = stack.enter_context(host_ollama(node, model)) if policy == "qwen" else []
            if policy == "qwen":
                report["inference"] = calls
            with tempfile.TemporaryDirectory(dir=directory, prefix=".camera-") as cache:
                try:
                    simulate(sim, owner, nodes, node, report, oracle, directory, Path(cache), model, target)
                finally:
                    # Preserve observed physics even if the app or transport failed.
                    if "physical" not in report and oracle.last_time == sim.data.time:
                        report["physical"] = oracle.report()
            if policy == "qwen":
                if calls and "error" in calls[-1]:
                    report["error"] = calls[-1]["error"]
                visual_steps = [s for s in report["steps"] if s.get("source") != "spatial_memory"]
                report["checks"]["qwen_chose_actions"] = model_chose_steps(calls, visual_steps, model)
            if target is not None:
                recalled = [s for s in report["steps"] if s.get("source") == "spatial_memory"]
                report["checks"]["used_recalled_target"] = (
                    0 < len(recalled) < len(report["steps"]) and recalled == report["steps"][:len(recalled)]
                    and all(s["target_id"] == target["target_id"]
                            and s["action"] == ("turn_left" if s["bearing_error_deg"] > 0 else "turn_right")
                            for s in recalled)
                )
        report["passed"] = all(report["checks"].values())
    except Exception as exc:
        report["error"] = f"{type(exc).__name__}: {exc}"
        (directory / "error.log").write_text(traceback.format_exc())
    finally:
        write_json(directory / "report.json", report)
        write_report(directory, report)
    return report


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--scene", type=Path, required=True, help="prepared scene.xml")
    parser.add_argument("--policy", choices=("both", "scripted", "qwen"), default="both")
    parser.add_argument("--layout", choices=("both", "original", "moved"), default="both")
    parser.add_argument("--model", default=MODEL, help="local Ollama vision model")
    parser.add_argument("--out", type=Path, required=True, help="new directory for receipts and camera frames")
    args = parser.parse_args()
    directory = args.out.expanduser().resolve()
    directory.mkdir(parents=True, exist_ok=False)
    # A separate, disposable Go2 is used for each independent trial.
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    reports = []
    with tempfile.TemporaryDirectory(prefix="wendy-approach-") as work:
        config = Path(work) / "entities.json"
        write_json(config, {"go2": "wendy-agent"})
        cli = Path(work) / "wendy"
        subprocess.run(["go", "build", "-o", cli, "./go/cmd/wendy"], cwd=REPO, check=True)
        subprocess.run([cli, "project", "validate", APP], check=True)
        for policy in ("scripted", "qwen") if args.policy == "both" else (args.policy,):
            for layout in ("original", "moved") if args.layout == "both" else (args.layout,):
                print(f"Starting {policy} / {layout}", flush=True)
                result = trial(cli, args.scene, config, directory / f"{policy}-{layout}", policy, layout, args.model)
                reports.append(result)
                write_index(directory, reports)
                print(f"{'PASS' if result['passed'] else 'FAIL'} {policy} / {layout}: "
                      f"{result.get('error') or result.get('physical', {})}", flush=True)
    print(directory / "index.html")
    return 0 if all(report["passed"] for report in reports) else 1


if __name__ == "__main__":
    sys.exit(main())
