"""Loopback task adapter for two physical Go2 models in one MuJoCo world.

Navigation uses simulator motion-capture pose and a synthetic line-of-sight
beacon. This is a coordination fixture, not a learned vision/localization test.
Only the physics thread integrates the world. Start grants a fresh generation;
Stop invalidates it, including delayed requests from the previous mission.
"""
import copy
import gzip
import hashlib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import math
import os
from pathlib import Path
import signal
import threading
import time
from urllib.parse import urlparse
import uuid

import mujoco
import numpy as np

from .physics import World

ROOT = Path(__file__).resolve().parent
THREE = ROOT.parents[1]/"DroneFormationMujoco/drone_formation/static/three"


class Runtime:
    def __init__(self, world=None):
        self.world = world or World()
        self.lock = threading.RLock()
        self.quit = threading.Event()
        self.generation = None
        self.tasks, self.requests, self.active = {}, {}, {}
        self.error = None
        self.thread = None
        self.scene_bytes = gzip.compress(json.dumps(self.world.scene(), separators=(",", ":")).encode())

    def start_mission(self):
        with self.lock:
            self.stop()
            if self.error:
                raise ValueError("Reset the world after a physics fault")
            self.generation = str(uuid.uuid4())
            return {"generation": self.generation}

    def stop(self):
        with self.lock:
            self.generation = None
            self.world.stop()
            for identity in list(self.active.values()):
                self.tasks[identity].update(state="cancelled", error="operator Stop")
            self.active.clear()
            return {"armed": False}

    def reset(self):
        with self.lock:
            self.stop()
            self.world.reset()
            self.error = None
            return {"armed": False, "epoch": self.world.snapshot()["epoch"]}

    def submit(self, robot, payload):
        with self.lock:
            if not isinstance(payload, dict):
                raise ValueError("request body must be a JSON object")
            if robot not in self.world.robots:
                raise ValueError("unknown robot")
            if not self.generation or payload.get("generation") != self.generation:
                raise PermissionError("mission generation expired; Start is required")
            request_id = payload.get("request_id")
            if not isinstance(request_id, str) or not 1 <= len(request_id) <= 200:
                raise ValueError("stable request_id required")
            digest = hashlib.sha256(json.dumps(payload, sort_keys=True, allow_nan=False).encode()).hexdigest()
            key = (robot, request_id)
            if key in self.requests:
                old_digest, identity = self.requests[key]
                if digest != old_digest:
                    raise ValueError("request_id was reused with different content")
                return {"task_id": identity}
            action = payload.get("action")
            if action not in {"search", "goto", "inspect"}:
                raise ValueError("supported actions: search, goto, inspect")
            timeout = float(payload.get("timeout_seconds", 90))
            if not math.isfinite(timeout) or not 1 <= timeout <= 180:
                raise ValueError("timeout_seconds must be 1..180")
            if robot in self.active:
                raise ValueError("robot already has an active task")
            if len(self.tasks) >= 500:
                raise ValueError("task history full; restart this development server")
            goal = None
            if action == "goto":
                goal = [float(payload.get(k, float("nan"))) for k in ("x", "y")]
                if not all(math.isfinite(v) for v in goal) or abs(goal[0]) > 3.2 or abs(goal[1]) > 2.2:
                    raise ValueError("goal outside bounded fixture floor")
                if np.linalg.norm(np.array(goal)-[2., 1.]) < .6:
                    raise ValueError("goal overlaps the target object")
            identity = str(uuid.uuid4())
            self.tasks[identity] = dict(task_id=identity, robot=robot, action=action, state="running",
                generation=self.generation, started=time.monotonic(), timeout=timeout, goal=goal,
                waypoint=0, capture_time_ns=round(self.world.data.time*1e9))
            self.requests[key] = digest, identity
            self.active[robot] = identity
            return {"task_id": identity}

    def task(self, robot, identity):
        with self.lock:
            task = self.tasks.get(identity)
            if task is None or task["robot"] != robot:
                raise ValueError("unknown task")
            return copy.deepcopy(task)

    def cancel(self, robot, identity):
        with self.lock:
            task = self.task(robot, identity)
            if task["state"] == "running":
                self._finish(identity, "cancelled", error="task cancelled")
            return self.task(robot, identity)

    def _finish(self, identity, state, **values):
        task = self.tasks[identity]
        task.update(state=state, **values)
        self.active.pop(task["robot"], None)
        self.world.stop(task["robot"])

    def observe(self, robot, snapshot):
        body = self.world.robots[robot].body_id
        target_id = self.world.model.geom("red_target").id
        target = self.world.data.geom_xpos[target_id].copy()
        pose = snapshot["robots"][robot]
        yaw = pose["yaw"]
        origin = np.asarray(pose["position"], dtype=float) + [.42*math.cos(yaw), .42*math.sin(yaw), .05]
        ray = target-origin
        distance = float(np.linalg.norm(ray))
        bearing = (math.atan2(ray[1], ray[0])-yaw+math.pi) % (2*math.pi)-math.pi
        if distance > 2.1 or distance < .05 or abs(bearing) > math.radians(60):
            return None
        hit = np.array([-1], dtype=np.int32)
        measured = mujoco.mj_ray(self.world.model, self.world.data, origin, ray/distance,
                                np.ones(6, dtype=np.uint8), 1, body, hit)
        if hit[0] != target_id:
            return None
        return {"target": {"x": float(target[0]), "y": float(target[1])},
                "observation": {"simulation_ns": round(self.world.data.time*1e9),
                    "epoch": snapshot["epoch"], "range_m": float(measured), "origin": origin.tolist(),
                    "sensor": "synthetic beacon identity and MuJoCo line-of-sight ray; not image recognition"}}

    def control(self):
        snapshot = self.world.snapshot()
        for robot, identity in list(self.active.items()):
            task = self.tasks[identity]
            if task["generation"] != self.generation:
                self._finish(identity, "cancelled", error="mission revoked")
                continue
            if time.monotonic()-task["started"] > task["timeout"]:
                self._finish(identity, "failed", error="task time budget exceeded")
                continue
            pose = snapshot["robots"][robot]
            position, yaw = np.asarray(pose["position"][:2]), pose["yaw"]
            if pose["position"][2] < .19 or pose["mode"] in {"fallen", "fault"}:
                self._finish(identity, "failed", error="robot posture invalid")
                continue
            if task["action"] in {"search", "inspect"}:
                observation = self.observe(robot, snapshot)
                if observation:
                    self._finish(identity, "succeeded", result=observation)
                    continue
                if task["action"] == "inspect":
                    self.world.command(robot, 0., 0., .3)
                    continue
            if task["action"] == "search":
                route = [[-1., -1.], [1., -1.], [2., -1.]]
                index = task["waypoint"]
                if index >= len(route):
                    self.world.command(robot, 0., 0., .35)
                    continue
                goal = route[index]
            else:
                goal = task["goal"]
            delta = np.asarray(goal)-position
            distance = np.linalg.norm(delta)
            if distance < .18:
                self.world.stop(robot)
                if task["action"] == "search":
                    task["waypoint"] += 1
                else:
                    self._finish(identity, "succeeded", result={"position": pose["position"],
                        "simulation_ns": round(self.world.data.time*1e9)})
                continue
            other_positions = [v["position"][:2] for key, v in snapshot["robots"].items() if key != robot]
            if any(np.linalg.norm(position-other) < .8 for other in other_positions):
                self.world.stop(robot)
                task["waiting_for_clearance"] = True
                continue
            task["waiting_for_clearance"] = False
            heading = (math.atan2(delta[1], delta[0])-yaw+math.pi) % (2*math.pi)-math.pi
            vx = min(.55, distance*.8) if abs(heading) < .45 else 0.
            self.world.command(robot, float(vx), 0., float(np.clip(heading*1.6, -.65, .65)))

    def snapshot(self):
        with self.lock:
            return {**self.world.snapshot(), "armed": self.generation is not None, "generation": self.generation,
                "last_error": self.error, "robot_tasks": {r: copy.deepcopy(self.tasks[i]) for r, i in self.active.items()},
                "transport": "localhost A2A to bounded simulator tasks", "localization": "simulated motion capture"}

    def run(self):
        clock, sim_clock = time.monotonic(), float(self.world.data.time)
        steps = 0
        while not self.quit.is_set():
            due = sim_clock+time.monotonic()-clock
            with self.lock:
                try:
                    for _ in range(25):
                        if self.world.data.time >= due:
                            break
                        if steps % 25 == 0:
                            self.control()
                        self.world.step()
                        steps += 1
                    if due-self.world.data.time > .25:
                        clock, sim_clock = time.monotonic(), float(self.world.data.time)
                except Exception as error:
                    self.error = str(error)
                    self.stop()
            self.quit.wait(.001)


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *_):
        pass

    def send(self, value, code=200):
        raw = json.dumps(value, allow_nan=False, separators=(",", ":")).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.send_header("Cache-Control", "no-store")
        self.end_headers()
        self.wfile.write(raw)

    def do_GET(self):
        path = urlparse(self.path).path
        runtime = self.server.runtime
        try:
            if path == "/api/state":
                return self.send(runtime.snapshot())
            if path == "/api/scene":
                raw, mime, encoding = runtime.scene_bytes, "application/json", "gzip"
            elif path.startswith("/api/robots/"):
                _, _, _, robot, _, task_id = path.split("/")
                return self.send(runtime.task(robot, task_id))
            else:
                static_root = getattr(self.server, "static_root", ROOT/"static")
                static = {"/": (static_root/"index.html", "text/html"),
                          "/viewer.js": (static_root/"viewer.js", "text/javascript")}
                for name in ("three.module.js", "three.core.js", "addons/controls/OrbitControls.js"):
                    static["/three/"+name] = THREE/name, "text/javascript"
                if path not in static:
                    return self.send({"error": "not found"}, 404)
                file, mime = static[path]
                raw, encoding = file.read_bytes(), None
            self.send_response(200)
            self.send_header("Content-Type", mime)
            self.send_header("Content-Length", str(len(raw)))
            if encoding:
                self.send_header("Content-Encoding", encoding)
            self.end_headers()
            self.wfile.write(raw)
        except (ValueError, KeyError) as error:
            self.send({"error": str(error)}, 404)

    def do_POST(self):
        runtime = self.server.runtime
        try:
            if self.headers.get("Origin"):
                origin = urlparse(self.headers["Origin"])
                if origin.hostname not in {"127.0.0.1", "localhost"}:
                    raise PermissionError("only local controls are accepted")
            size = int(self.headers.get("Content-Length", 0))
            if not 0 <= size <= 8192:
                raise ValueError("request exceeds budget")
            body = json.loads(self.rfile.read(size) or b"{}")
            if not isinstance(body, dict):
                raise ValueError("request body must be a JSON object")
            path = urlparse(self.path).path
            if path == "/api/start":
                return self.send(runtime.start_mission())
            if path == "/api/stop":
                return self.send(runtime.stop())
            if path == "/api/reset":
                return self.send(runtime.reset())
            parts = path.split("/")
            if len(parts) == 5 and parts[1:3] == ["api", "robots"] and parts[4] == "task":
                return self.send(runtime.submit(parts[3], body), 202)
            if len(parts) == 7 and parts[1:3] == ["api", "robots"] and parts[6] == "cancel":
                return self.send(runtime.cancel(parts[3], parts[5]))
            return self.send({"error": "not found"}, 404)
        except PermissionError as error:
            self.send({"error": str(error)}, 403)
        except (ValueError, KeyError, TypeError) as error:
            self.send({"error": str(error)}, 400)


def main():
    runtime = Runtime()
    server = ThreadingHTTPServer(("127.0.0.1", int(os.environ.get("COOP_SIM_PORT", "8905"))), Handler)
    server.runtime = runtime
    runtime.thread = threading.Thread(target=runtime.run, daemon=True)
    runtime.thread.start()
    def stop(*_):
        runtime.stop()
        runtime.quit.set()
        threading.Thread(target=server.shutdown, daemon=True).start()
    signal.signal(signal.SIGTERM, stop)
    signal.signal(signal.SIGINT, stop)
    print(f"Two Go2 physics models at http://127.0.0.1:{server.server_port}; waiting for Start", flush=True)
    try:
        server.serve_forever()
    finally:
        runtime.stop()
        runtime.quit.set()
        runtime.thread.join(2)
        server.server_close()


if __name__ == "__main__":
    main()
