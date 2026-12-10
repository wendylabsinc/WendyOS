"""Run a Wendy Agent or Wendy Lite instance attached to each configured scene entity."""
import argparse
import hashlib
import io
import json
import math
import os
import re
import shlex
import signal
import sys
import tempfile
import time
from contextlib import ExitStack, contextmanager
from pathlib import Path

if __package__ in (None, ""):
    sys.path.insert(0, str(Path(__file__).resolve().parent.parent))
    __package__ = "go2_scene"

# Each attachment names a rigid body and a camera in room.py.
ROOM_DEVICES = {
    "go2": ("base", "go2_front"),
    "ip-camera": ("ip_camera_mount", "ip_camera"),
    "esp32-sensorlink": ("esp32_mount", "esp32_sensorlink"),
}
OPTIONS = {"wendy-agent": {"binary"}, "wendy-lite": {"firmware", "emulator"}}


def distinct(pairs):
    result = dict(pairs)
    if len(result) != len(pairs):
        raise ValueError("duplicate key in entity configuration")
    return result


def load_config(path, model):
    path = Path(path).expanduser().resolve()
    entries = json.loads(path.read_text(), object_pairs_hook=distinct)
    if not isinstance(entries, dict) or not entries:
        raise ValueError("configure at least one scene entity")
    nodes = {}
    for name, spec in entries.items():
        if not re.fullmatch(r"[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?", name):
            raise ValueError(f"invalid entity name: {name}")
        if isinstance(spec, str):
            spec = {"runtime": spec}
        if not isinstance(spec, dict) or not isinstance(spec.get("runtime"), str) or spec["runtime"] not in OPTIONS:
            raise ValueError(f"{name} requires runtime wendy-agent or wendy-lite")
        runtime = spec["runtime"]
        unknown = set(spec) - OPTIONS[runtime] - {"body", "camera", "runtime"}
        if unknown:
            raise ValueError(f"{name}: unknown option(s) {', '.join(sorted(unknown))}")
        body, camera = ROOM_DEVICES.get(name, (None, None))
        body, camera = spec.get("body", body), spec.get("camera", camera)
        if not isinstance(body, str) or not body or not isinstance(camera, str) or not camera:
            raise ValueError(f"{name} requires a body and a camera in this scene")
        try:
            body_id = model.body(body).id
            camera_id = model.camera(camera).id
        except KeyError as exc:
            raise ValueError(f"{name}: unknown scene body {body!r} or camera {camera!r}") from exc
        parent = model.cam_bodyid[camera_id]
        while parent and parent != body_id:
            parent = model.body_parentid[parent]
        if parent != body_id:
            raise ValueError(f"{name}: camera {camera} is not attached to {body}")
        node = {"runtime": runtime, "body": body, "camera": camera}
        for key in OPTIONS[runtime]:
            value = spec.get(key)
            if value is not None:
                if not isinstance(value, str) or not value:
                    raise ValueError(f"{name}: expected a path for {key}")
                node[key] = (path.parent / Path(value).expanduser()).resolve()
        if runtime == "wendy-lite" and "firmware" not in node:
            firmware = os.getenv("WENDY_SIM_LITE_FIRMWARE")
            if not firmware:
                raise ValueError(f"{name}: set firmware or WENDY_SIM_LITE_FIRMWARE to a Wendy Lite build")
            node["firmware"] = Path(firmware).expanduser().resolve()
        nodes[name] = node
    return nodes


def write_bytes(path, value):
    # One publisher owns this new session directory.
    staged = path.with_name("." + path.name + ".tmp")
    staged.write_bytes(value)
    staged.replace(path)


def write_json(path, value):
    write_bytes(path, (json.dumps(value, indent=2, allow_nan=False) + "\n").encode())


def write_session_shell(directory, cli_bin, config):
    """Select this checkout's CLI and this session from a separate app directory."""
    directory = directory.resolve()
    profile = directory / ".cli"
    profile.mkdir(mode=0o700)
    checkout = Path(__file__).resolve().parents[4]
    script = directory / "env.sh"
    exports = {
        "WENDY_CONFIG_DIR": profile,
        "WENDY_SCENE_SESSION": directory / "session.json",
    }
    firmware = {spec["firmware"] for spec in config.values() if spec["runtime"] == "wendy-lite"}
    if len(firmware) == 1:
        exports["WENDY_SIM_LITE_FIRMWARE"] = firmware.pop()
    environment = " ".join(f"{key}={shlex.quote(str(value))}" for key, value in exports.items())
    script.write_text(
        f"(cd {shlex.quote(str(checkout))} && GOBIN={shlex.quote(cli_bin)} go install ./go/cmd/wendy) &&\n"
        f"export {environment} PATH={shlex.quote(cli_bin)}:\"$PATH\"\n"
    )
    return script


class SceneInputs:
    def __init__(self, directory, config, model, renderer):
        import mujoco
        self.directory = directory
        self.config = config
        self.model = model
        self.renderer = renderer
        self.kinematics = mujoco.MjData(model)
        self.samples = 0
        self.probes = []
        self.next_probe = 0.
        self.remote = None
        for name in config:
            (directory / name / "input").mkdir(parents=True)

    def check(self):
        for probe in self.probes:
            probe()
        self.next_probe = time.monotonic() + 5

    def publish(self, data):
        import mujoco
        from PIL import Image
        if time.monotonic() >= self.next_probe:
            self.check()
        pose = self.kinematics
        pose.qpos[:] = data.qpos
        pose.mocap_pos[:] = data.mocap_pos
        pose.mocap_quat[:] = data.mocap_quat
        mujoco.mj_kinematics(self.model, pose)
        mujoco.mj_camlight(self.model, pose)
        for name, spec in self.config.items():
            self.renderer.update_scene(pose, camera=spec["camera"])
            image = io.BytesIO()
            Image.fromarray(self.renderer.render()).save(image, format="JPEG", quality=85)
            frame = image.getvalue()
            directory = self.directory / name / "input"
            body = self.model.body(spec["body"]).id
            write_bytes(directory / "frame.jpg", frame)
            write_json(directory / "observation.json", {
                "entity": name, "body": spec["body"], "camera": spec["camera"],
                "sequence": self.samples, "time_s": float(data.time),
                "position_m": pose.xpos[body].tolist(), "quaternion_wxyz": pose.xquat[body].tolist(),
                "frame_sha256": hashlib.sha256(frame).hexdigest(),
            })
        self.samples += 1


@contextmanager
def entity_session(config_path, directory, model, data, renderer, *, remote=False):
    config = load_config(config_path, model)
    if remote:
        go2 = config.get("go2", {})
        if (go2.get("runtime"), go2.get("body"), go2.get("camera")) != ("wendy-agent", *ROOM_DEVICES["go2"]):
            raise ValueError("The scene remote requires a go2 Wendy Agent bound to base and go2_front")
    directory = Path(directory)
    directory.mkdir(parents=True, exist_ok=False)
    inputs = None
    state = {"status": "starting", "entities": {}}
    receipt = directory / "session.json"
    write_json(receipt, state)
    try:
        inputs = SceneInputs(directory, config, model, renderer)
        with ExitStack() as stack:
            inputs.publish(data)
            agents = {}
            cli_bin = stack.enter_context(tempfile.TemporaryDirectory(prefix="wendy-scene-cli-"))
            script = write_session_shell(directory, cli_bin, config)
            state["wendy_config_dir"] = str(script.parent / ".cli")
            for name, spec in config.items():
                path = directory / name
                if spec["runtime"] == "wendy-agent":
                    from .agent_node import AgentNodes
                    binary = spec.get("binary")
                    if binary not in agents:
                        agents[binary] = stack.enter_context(AgentNodes(agent_binary=binary))
                    if remote and name == "go2":
                        node = agents[binary].start(name, input_dir=path / "input", remote=True)
                        inputs.remote = node.remote
                    else:
                        node = agents[binary].start(name, input_dir=path / "input")
                    evidence = node.readiness
                    inputs.probes.append(node.probe)
                else:
                    from .lite_node import lite_node
                    evidence = stack.enter_context(lite_node(name, spec["firmware"], path / "input",
                                                              path / "runtime", emulator=spec.get("emulator"),
                                                              register_probe=inputs.probes.append))
                state["entities"][name] = {**evidence, "runtime": spec["runtime"],
                                           "body": spec["body"], "camera": spec["camera"]}
                write_json(receipt, state)
            state["status"] = "ready"
            write_json(receipt, state)
            print(f"Entity endpoints: {receipt}", flush=True)
            print(f"  source {shlex.quote(str(script))}", flush=True)
            for name, entry in state["entities"].items():
                endpoint = entry.get("endpoint") or entry.get("uart_endpoint")
                print(f"  scene:{name} ({entry['runtime']}) {endpoint}", flush=True)
            yield inputs
            inputs.check()
        state["status"] = "stopped"
    except KeyboardInterrupt:
        state["status"] = "stopped"
        raise
    except BaseException as exc:
        state.update(status="failed", error=str(exc))
        raise
    finally:
        state["observation_count_per_entity"] = inputs.samples if inputs else 0
        write_json(receipt, state)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--scene", required=True, type=Path)
    parser.add_argument("--config", type=Path, required=True, help="runtime per entity in JSON")
    parser.add_argument("--out", type=Path, help="new session directory")
    parser.add_argument("--remote", action="store_true", help="let Go2 apps drive the robot with its leased remote")
    parser.add_argument("--seconds", type=float, help="stop after this many simulated seconds (default: until Ctrl-C)")
    args = parser.parse_args()
    if args.seconds is not None and (not math.isfinite(args.seconds) or args.seconds <= 0):
        parser.error("--seconds must be finite and positive")
    import mujoco

    from .capture import make_sim, step
    sim, owner = make_sim(args.scene.expanduser().resolve())
    output = args.out or Path(tempfile.mkdtemp(prefix="wendy-entities-")) / "session"

    signal.signal(signal.SIGTERM, signal.default_int_handler)
    try:
        with mujoco.Renderer(sim.model, height=240, width=320) as renderer, entity_session(
                args.config, output, sim.model, sim.data, renderer, remote=args.remote) as nodes:
            start = time.monotonic()
            advance = nodes.remote.step if args.remote else step
            next_publish = .2
            while args.seconds is None or sim.data.time < args.seconds - 1e-8:
                until = sim.data.time + (.01 if args.remote else .2)
                if args.seconds is not None:
                    until = min(until, args.seconds)
                while sim.data.time < until - 1e-8:
                    advance(sim, owner)
                if sim.data.time >= next_publish - 1e-8 or until == args.seconds:
                    nodes.publish(sim.data)
                    next_publish += .2
                time.sleep(max(0, start + sim.data.time - time.monotonic()))
    except KeyboardInterrupt:
        return 130
    finally:
        sim.release(owner)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
