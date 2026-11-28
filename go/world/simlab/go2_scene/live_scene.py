"""Run the test room and its Go2 walking controller in the native MuJoCo viewer."""

import argparse
import signal
import tempfile
import time
from contextlib import ExitStack
from pathlib import Path
from queue import Empty, SimpleQueue

import mujoco
import mujoco.viewer
from capture import DURATION, make_sim, step
from entities import entity_session

CAMERAS = ("go2_front", "ip_camera", "esp32_sensorlink")
PUBLISH_PERIOD_S = 0.2


def select_camera(camera, model, key):
    if key == "0":
        camera.type = mujoco.mjtCamera.mjCAMERA_FREE
        camera.lookat[:] = [1.4, 0.3, 0.36]
        camera.distance = 6.9
        camera.azimuth = 108
        camera.elevation = -27
    else:
        camera.fixedcamid = model.camera(CAMERAS[int(key) - 1]).id
        camera.type = mujoco.mjtCamera.mjCAMERA_FIXED


def view(sim, camera, nodes):
    commands = SimpleQueue()
    paused = False
    next_publish = PUBLISH_PERIOD_S
    remote = nodes.remote if nodes else None
    advance = remote.step if remote else step
    end = float("inf") if remote else DURATION
    print("The Go2 is waiting for remote commands." if remote else "R restarts the route.")
    print("P pauses. Keys 0–3 select orbit, Go2, IP camera, and ESP32.", flush=True)
    with mujoco.viewer.launch_passive(
        sim.model, sim.data, key_callback=commands.put
    ) as viewer:
        with viewer.lock():
            select_camera(viewer.cam, sim.model, str(("orbit", *CAMERAS).index(camera)))
        start = time.monotonic()
        while viewer.is_running():
            reset = False
            with viewer.lock():
                while True:
                    try:
                        code = commands.get_nowait()
                    except Empty:
                        break
                    key = chr(code).upper() if 0 <= code < 128 else ""
                    if key == "R" and not remote:
                        reset = True
                        sim.reset()
                        sim.arm()
                        paused = False
                        start = time.monotonic()
                    elif key == "P":
                        paused = not paused
                        start = time.monotonic() - float(sim.data.time)
                    elif key in ("0", "1", "2", "3"):
                        select_camera(viewer.cam, sim.model, key)
                # The terminal posture stays visible so camera views remain usable.
                if not reset and not paused and sim.data.time + 1e-8 < end:
                    # Catch up at most 40 ms per repaint if the host stalls.
                    until = min(
                        end, time.monotonic() - start, sim.data.time + 0.04
                    )
                    while sim.data.time + 1e-8 < until:
                        advance(sim, sim.owner)
            if nodes:
                if reset or sim.data.time + 1e-8 >= next_publish:
                    nodes.publish(sim.data)
                    next_publish = (
                        int((sim.data.time + 1e-8) / PUBLISH_PERIOD_S) + 1
                    ) * PUBLISH_PERIOD_S
                elif time.monotonic() >= nodes.next_probe:
                    # Runtime health checks continue while physics is paused.
                    nodes.check()
            viewer.sync()
            time.sleep(0.008)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("-ApplePersistenceIgnoreState", help=argparse.SUPPRESS)
    parser.add_argument("--scene", type=Path, required=True, help="prepared scene.xml")
    parser.add_argument("--camera", choices=("orbit", *CAMERAS), default="orbit")
    parser.add_argument(
        "--check",
        action="store_true",
        help="load the model, select each camera, and step the controller headlessly",
    )
    parser.add_argument(
        "--entities", type=Path, help="boot devices from this entity configuration"
    )
    parser.add_argument("--remote", action="store_true", help="let Go2 apps drive the robot with its leased remote")
    parser.add_argument(
        "--out",
        type=Path,
        help="new entity session directory (default: temporary directory)",
    )
    args = parser.parse_args()
    if args.out and not args.entities:
        parser.error("--out requires --entities")
    if args.remote and not args.entities:
        parser.error("--remote requires --entities")
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    sim, owner = make_sim(args.scene.expanduser().resolve())
    try:
        with ExitStack() as stack:
            nodes = None
            if args.entities:
                out = (
                    args.out or Path(tempfile.mkdtemp(prefix="wendy-view-")) / "session"
                )
                renderer = stack.enter_context(
                    mujoco.Renderer(sim.model, height=240, width=320)
                )
                nodes = stack.enter_context(
                    entity_session(args.entities, out, sim.model, sim.data, renderer, remote=args.remote)
                )
            if args.check:
                camera = mujoco.MjvCamera()
                for key in "0123":
                    select_camera(camera, sim.model, key)
                advance = nodes.remote.step if args.remote else step
                for _ in range(round(PUBLISH_PERIOD_S / sim.model.opt.timestep)):
                    advance(sim, owner)
                if nodes:
                    nodes.publish(sim.data)
                print(
                    f"Loaded {sim.model.ncam} cameras, {sim.model.nu} actuators, t={sim.data.time:.3f} s"
                )
            else:
                view(sim, args.camera, nodes)
    except KeyboardInterrupt:
        return 130
    finally:
        if sim.owner is not None:
            sim.release(sim.owner)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
