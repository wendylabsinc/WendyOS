"""Private in-VM Dex3 trial service. Only the twin in the guest calls this."""

import io
import json
import math
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from uuid import uuid4

import mujoco
import numpy as np
from coke_demo.ros_bridge import ROSBridge
from coke_demo.scene import CokeScene
from PIL import Image


def desk_pose(scene):
    g = scene.model.geom("right_table").id
    center = scene.data.geom_xpos[g].copy()
    axes = scene.data.geom_xmat[g].reshape(3, 3).copy()
    half = scene.model.geom_size[g, :2] - 0.035
    uv = (axes.T @ (scene.initial_can - center))[:2] / half
    return center, axes, half, uv


class Worker:
    def __init__(self):
        self.lock = threading.Lock()
        self.pending = None
        self.cancel = threading.Event()
        self.status = {"phase": "loading"}
        self.image = b""

    def request(self, data):
        uv = data.get("uv")
        if (
            not isinstance(uv, list)
            or len(uv) != 2
            or not all(
                type(v) in (float, int) and math.isfinite(v) and abs(v) <= 1 for v in uv
            )
        ):
            raise ValueError("Placement must be on the tabletop")
        mode = data.get("controller", "expert")
        if mode not in ("expert", "ros"):
            raise ValueError("Choose expert or ros")
        with self.lock:
            if self.status["phase"] not in ("idle", "finished"):
                raise ValueError("Dex3 is busy or unavailable")
            episode = uuid4().hex
            self.cancel.clear()
            self.pending = (episode, uv, mode)
            self.status = {
                **self.status,
                "phase": "starting",
                "episode": episode,
                "metrics": {},
            }
            return {"episode": episode}

    def run(self):
        scene = CokeScene(Path("expert"))
        scene.reset()
        center, axes, half, ref = desk_pose(scene)
        ros = ROSBridge(
            scene.names,
            camera_fovy=float(
                scene.model.cam_fovy[scene.model.camera("robot_rgbd").id]
            ),
            joint_bounds=scene.target_bounds,
        )
        ros.start()
        self.status = {
            "phase": "idle",
            "reference_uv": ref.tolist(),
            "ros": ros.status(),
        }
        active = False
        last_camera = None
        while True:
            tick = time.monotonic()
            with self.lock:
                pending, self.pending = self.pending, None
            if pending:
                episode, uv, mode = pending
                scene.reset()
                center, axes, half, _ = desk_pose(scene)
                xy = (center + axes[:, :2] @ (half * np.array(uv)))[:2]
                joint = scene.model.body_jntadr[scene.can]
                addr = scene.model.jnt_qposadr[joint]
                scene.data.qpos[addr : addr + 2] = xy
                mujoco.mj_forward(scene.model, scene.data)
                scene.initial_can = scene.data.xpos[scene.can].copy()
                ros.clear_commands()
                active = True
                start = tick
                self.status = {
                    **self.status,
                    "episode": episode,
                    "controller": mode,
                    "phase": "running",
                    "initial_can_xyz": scene.initial_can.tolist(),
                    "uv": uv,
                }
            obs = scene.observation()
            ros.publish(
                obs,
                {
                    "phase": self.status["phase"],
                    "mode": self.status.get("controller", "idle"),
                },
            )
            key = scene.epoch, obs["camera_frame"]
            if key != last_camera:
                out = io.BytesIO()
                Image.fromarray(obs["rgb_u8"]).save(out, format="JPEG")
                self.image = out.getvalue()
                last_camera = key
            if active:
                reason = None
                if self.cancel.is_set() or ros.take_event() in ("pause", "reset"):
                    reason = "stopped"
                elif tick - start > 1800 or scene.frame >= len(scene.references):
                    reason = "budget exhausted"
                else:
                    if mode == "expert":
                        ros.send_target(scene.references[scene.frame])
                    target = ros.take_command(
                        timeout=0.3 if mode == "expert" else 0.025
                    )
                    if mode == "expert" and (
                        target is None
                        or not np.allclose(
                            target, scene.references[scene.frame], rtol=0, atol=1e-10
                        )
                    ):
                        reason = "expert setpoint did not round-trip on ROS 2"
                    elif target is not None:
                        scene.step(target)
                        if scene.metrics()["pickup_passed"]:
                            reason = "lifted"
                self.status = {
                    **self.status,
                    "frame": scene.frame,
                    "metrics": scene.metrics(),
                    "ros": ros.status(),
                    "phase": "finished" if reason else "running",
                    "reason": reason,
                }
                active = reason is None
            time.sleep(max(0, (0.025 if active else 0.1) - (time.monotonic() - tick)))


if __name__ == "__main__":
    worker = Worker()

    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *args):
            pass

        def reply(self, code, data, mime="application/json"):
            raw = (
                json.dumps(data, allow_nan=False).encode()
                if mime == "application/json"
                else data
            )
            self.send_response(code)
            self.send_header("Content-Type", mime)
            self.send_header("Content-Length", str(len(raw)))
            self.end_headers()
            self.wfile.write(raw)

        def do_GET(self):
            if self.path == "/state":
                self.reply(200, worker.status)
            elif self.path == "/camera.jpg":
                self.reply(200, worker.image, "image/jpeg")
            else:
                self.reply(404, {})

        def do_POST(self):
            try:
                if self.path == "/stop":
                    worker.cancel.set()
                    self.reply(200, {})
                elif self.path == "/trial":
                    size = int(self.headers.get("Content-Length", 0))
                    if not 0 < size <= 2048:
                        raise ValueError("Invalid trial")
                    self.reply(202, worker.request(json.loads(self.rfile.read(size))))
                else:
                    self.reply(404, {})
            except ValueError as exc:
                self.reply(409, {"error": str(exc)})

    service = ThreadingHTTPServer(("127.0.0.1", 8895), Handler)
    threading.Thread(target=service.serve_forever, daemon=True).start()
    worker.run()
