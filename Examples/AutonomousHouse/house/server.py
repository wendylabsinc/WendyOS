"""Private simulator API; the Go agent gateway owns the browser and A2A tasks."""
import argparse
import hmac
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
import threading
import time

from .world import World
from .learning import Learner
from .appcheck import validate
from .vision import Vision


class Server(ThreadingHTTPServer):
    daemon_threads = True

    def __init__(self, address, world, token):
        super().__init__(address, Handler)
        self.world, self.token = world, token
        self.learner = Learner(os.path.join(os.environ.get("HOUSE_STATE_DIR", "/tmp/wendy-house-state"), "learning"))
        self.vision = Vision(world, os.environ.get("HOUSE_CAMERA_MODEL", ""),
                             os.environ.get("HOUSE_LIVE_CAMERA", ""),
                             os.path.join(os.environ.get("HOUSE_STATE_DIR", "/tmp/wendy-house-state"), "camera-training"))


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *_):
        pass

    def reply(self, value, code=200):
        raw = json.dumps(value, allow_nan=False, separators=(",", ":")).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.send_header("Cache-Control", "no-store")
        self.end_headers()
        self.wfile.write(raw)

    def handle_request(self):
        if not hmac.compare_digest(self.headers.get("Authorization", ""), "Bearer " + self.server.token):
            self.reply({"error": "authentication required"}, 401)
            return
        try:
            world = self.server.world
            if self.command == "GET" and self.path == "/state":
                state = world.snapshot()
                state["vision"] = self.server.vision.snapshot()
                self.reply(state)
                return
            if self.command == "GET" and self.path == "/vision":
                import base64
                state = self.server.vision.snapshot()
                with self.server.vision.lock:
                    state["images"] = {key: "data:image/jpeg;base64," + base64.b64encode(value).decode()
                                       for key, value in self.server.vision.frames.items()}
                self.reply(state)
                return
            if self.command == "GET" and self.path == "/site":
                site = self.server.vision.site
                self.reply({"site": site.data if site else None})
                return
            if self.command == "GET" and self.path.startswith("/tasks/"):
                with world.lock:
                    task = world.tasks.get(self.path.removeprefix("/tasks/"))
                    self.reply(task or {"error": "task not found"}, 200 if task else 404)
                return
            if self.command == "GET" and self.path.startswith("/learning/"):
                self.reply(self.server.learner.status(self.path.removeprefix("/learning/")))
                return
            if self.command != "POST":
                self.reply({"error": "route not found"}, 404)
                return
            size = int(self.headers.get("Content-Length", "0"))
            limit = 131072 if self.path == "/validate-app" else 16384
            if not 1 <= size <= limit:
                raise ValueError("request body too large or empty")
            value = json.loads(self.rfile.read(size), parse_constant=lambda _: (_ for _ in ()).throw(ValueError("finite numbers required")))
            if not isinstance(value, dict):
                raise ValueError("request must be an object")
            if self.path == "/start":
                result = world.start()
            elif self.path == "/stop":
                result = world.stop()
            elif self.path == "/reset":
                result = world.reset()
            elif self.path == "/appliance":
                result = world.appliance(**value)
            elif self.path == "/skill":
                result = world.submit(**value)
            elif self.path == "/learn":
                with world.lock:
                    world.admit(value.get("generation"))
                result = self.server.learner.submit()
            elif self.path == "/vision/train":
                if not self.server.vision.training:
                    raise ValueError("Live camera and real scan landmarks are required")
                result = self.server.vision.training.submit()
            elif self.path in ('/vision/calibration/start', '/vision/calibration/solve', '/vision/calibration/cancel'):
                calibration = self.server.vision.calibration
                if not calibration:
                    raise ValueError('A live camera is required')
                result = getattr(calibration, self.path.rsplit('/', 1)[1])()
            elif self.path == '/vision/references/build':
                if not self.server.vision.references:
                    raise ValueError('A live camera and imported scan are required')
                result = self.server.vision.references.submit()
            elif self.path == "/validate-app":
                result = validate(value.get("html"), world.snapshot())
            else:
                self.reply({"error": "route not found"}, 404)
                return
            self.reply(result)
        except (ValueError, KeyError, TypeError) as error:
            self.reply({"error": str(error)}, 400)

    do_GET = handle_request
    do_POST = handle_request


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--port", type=int, default=8955)
    args = parser.parse_args()
    token = os.environ.get("HOUSE_SIM_TOKEN", "")
    if len(token) < 32:
        raise SystemExit("HOUSE_SIM_TOKEN must contain at least 32 characters")
    world = World()
    stopped = threading.Event()
    def tick():
        deadline = time.monotonic()
        while not stopped.is_set():
            world.step()
            deadline += .02
            stopped.wait(max(0., deadline - time.monotonic()))
            if deadline < time.monotonic() - .2:
                deadline = time.monotonic()
    thread = threading.Thread(target=tick, daemon=True)
    thread.start()
    server = Server(("127.0.0.1", args.port), world, token)
    try:
        print(f"House physics ready on 127.0.0.1:{server.server_port}", flush=True)
        server.serve_forever()
    finally:
        stopped.set()
        thread.join()
        server.vision.close()
        server.server_close()


if __name__ == "__main__":
    main()
