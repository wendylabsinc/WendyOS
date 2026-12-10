"""Approach the tan floor box through a leased simulated Go2 remote."""
import hashlib
import json
import math
import threading
import time
import uuid
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.request import Request, urlopen

from policy import ACTIONS, MODEL, decide

CAMERA = "http://127.0.0.1:18080"
REMOTE = "http://127.0.0.1:8903/api"
MAX_ACTIONS = 30


def read(url):
    with urlopen(url, timeout=2) as response:
        return response.read()


def camera_observation(after_sequence):
    deadline = time.monotonic() + 4
    while time.monotonic() < deadline:
        sample = json.loads(read(CAMERA + "/observation.json"))
        if sample["body"] != "base" or sample["camera"] != "go2_front":
            raise ValueError("approach requires the simulated Go2 front camera")
        if sample["sequence"] > after_sequence:
            frame = read(CAMERA + "/frame.jpg")
            if hashlib.sha256(frame).hexdigest() == sample["frame_sha256"]:
                return sample, frame
        time.sleep(.04)
    raise TimeoutError("no new matching Go2 frame")


def camera_frame(after_sequence):
    sample, frame = camera_observation(after_sequence)
    return sample["sequence"], frame


def memory_turn(target, pose):
    x, y, _ = pose["position_m"]
    w, qx, qy, qz = pose["quaternion_wxyz"]
    tx, ty, _ = target["position_m"]
    if not all(math.isfinite(v) for v in (x, y, w, qx, qy, qz, tx, ty)):
        raise ValueError("unusable pose for recalled target")
    yaw = math.atan2(2 * (w*qz + qx*qy), 1 - 2 * (qy*qy + qz*qz))
    delta = math.degrees(math.remainder(math.atan2(ty-y, tx-x) - yaw, 2 * math.pi))
    if abs(delta) <= 12:
        return None
    return {"source": "spatial_memory", "target_id": target["target_id"], "bearing_error_deg": delta,
            "action": "turn_left" if delta > 0 else "turn_right",
            "observation": f"Remembered box is {abs(delta):.0f}° to the {'left' if delta > 0 else 'right'}."}


def post_remote(route, body):
    request = Request(REMOTE + "/" + route, json.dumps(body).encode(), {"Content-Type": "application/json"})
    with urlopen(request, timeout=2) as response:
        return json.load(response)


def pulse(action):
    key = ACTIONS[action]
    session = post_remote("enable", {})["session"]
    sequence = 0
    # An Ollama request can take seconds. Only hold the lease during the
    # bounded button press, and let the walking controller settle on release.
    duration = {"forward": .95, "turn_left": .45, "turn_right": .45, "stop": 0}[action]
    deadline = time.monotonic() + duration
    try:
        while True:
            sequence += 1
            post_remote("drive", {"session": session, "sequence": sequence, "keys": [key] if key else [],
                                  "speed": .55, "turn_speed": .6})
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                break
            time.sleep(min(.05, remaining))
    finally:
        post_remote("release", {"session": session, "sequence": sequence + 1})
    time.sleep(.7)


class Controller:
    def __init__(self):
        self.lock = threading.Lock()
        self.result = {"run_id": None, "state": "idle", "steps": []}

    def status(self):
        with self.lock:
            return {**self.result, "steps": list(self.result["steps"])}

    def start(self, body):
        if (not isinstance(body, dict) or set(body) - {"policy", "model", "target"}
                or body.get("policy") not in ("scripted", "qwen")):
            raise ValueError("choose policy scripted or qwen")
        policy = body["policy"]
        model = body.get("model", MODEL)
        if type(model) is not str or not model.strip():
            raise ValueError("model must be a nonempty Ollama model name")
        target = body.get("target")
        if target is not None:
            if (not isinstance(target, dict) or set(target) != {"target_id", "position_m"}
                    or not isinstance(target["target_id"], str) or not target["target_id"]
                    or not isinstance(target["position_m"], list) or len(target["position_m"]) != 3
                    or any(type(v) not in (int, float) or not math.isfinite(v) for v in target["position_m"])):
                raise ValueError("target requires a memory object ID and three finite scene coordinates")
        with self.lock:
            if self.result["state"] == "running":
                raise RuntimeError("an approach is already running")
            self.result = {"run_id": uuid.uuid4().hex, "state": "running", "policy": policy,
                           "model": model if policy == "qwen" else None, "steps": []}
            threading.Thread(target=self.run, args=(policy, model, target), daemon=True).start()
            return {**self.result, "steps": []}

    def run(self, policy, model, target=None):
        try:
            sequence = json.loads(read(CAMERA + "/observation.json"))["sequence"]
            for _ in range(MAX_ACTIONS):
                if target is not None:
                    pose, frame = camera_observation(sequence)
                    sequence = pose["sequence"]
                    step = memory_turn(target, pose)
                    if step is None:
                        target = None  # The current image now faces the remembered location.
                else:
                    sequence, frame = camera_frame(sequence)
                    step = None
                if step is None:
                    step = decide(policy, model, frame)
                if step["action"] != "stop":
                    # Inference can outlast a camera outage. Require the publisher
                    # to advance again after the decision before taking a lease.
                    latest = json.loads(read(CAMERA + "/observation.json"))["sequence"]
                    camera_frame(max(sequence, latest))
                pulse(step["action"])
                step.update(sequence=sequence, frame_sha256=hashlib.sha256(frame).hexdigest())
                with self.lock:
                    self.result["steps"].append(step)
                    if step["action"] == "stop":
                        self.result["state"] = "stopped"
                        return
            raise RuntimeError(f"no stop after {MAX_ACTIONS} camera decisions")
        except Exception as exc:
            with self.lock:
                self.result.update(state="failed", error=str(exc))


class Handler(BaseHTTPRequestHandler):
    def reply(self, status, value):
        data = json.dumps(value, allow_nan=False).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_GET(self):
        if self.path == "/status":
            self.reply(200, self.server.controller.status())
        else:
            self.send_error(404)

    def do_POST(self):
        if self.path != "/start":
            self.send_error(404)
            return
        if self.headers.get_content_type() != "application/json":
            self.send_error(415)
            return
        try:
            length = int(self.headers.get("Content-Length", 0))
            if not 0 < length <= 4096:
                raise ValueError("expected a JSON body up to 4096 bytes")
            result = self.server.controller.start(json.loads(self.rfile.read(length)))
        except (TypeError, ValueError) as exc:
            self.reply(400, {"error": str(exc)})
        except RuntimeError as exc:
            self.reply(409, {"error": str(exc)})
        else:
            self.reply(202, result)

    def log_message(self, *args):
        pass


if __name__ == "__main__":
    with ThreadingHTTPServer(("127.0.0.1", 18081), Handler) as server:
        server.controller = Controller()
        server.serve_forever()
