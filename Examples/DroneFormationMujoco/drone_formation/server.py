"""Dependency-free HTTP server: the viewer, a live state stream and health checks."""

from __future__ import annotations

import json
import ipaddress
import os
import signal
import subprocess
import sys
import tempfile
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from urllib.parse import urlparse

from .scene import SceneAsset
from .simulation import Simulation


HOST = os.environ.get("DRONE_FORMATION_HOST", "0.0.0.0")
PORT = int(os.environ.get("DRONE_FORMATION_PORT", "8879"))
STATIC_ROOT = Path(__file__).resolve().parent / "static"
STATE_HZ = 60
WIND_EVERY = 4  # send the wind grid with every fourth state (15 Hz)
STATIC_FILES = {
    "/": ("index.html", "text/html; charset=utf-8"),
    "/viewer.js": ("viewer.js", "text/javascript; charset=utf-8"),
    # Fetched by drone_formation.assets from a pinned three.js commit.
    "/three/three.module.js": ("three/three.module.js", "text/javascript; charset=utf-8"),
    "/three/three.core.js": ("three/three.core.js", "text/javascript; charset=utf-8"),
    "/three/addons/controls/OrbitControls.js": ("three/addons/controls/OrbitControls.js", "text/javascript; charset=utf-8"),
}


def _reject_json_constant(value):
    raise ValueError(f"Non-finite JSON value: {value}")


class SwarmDemo:
    """One external UDP controller, owned by this local viewer session."""
    def __init__(self, simulation):
        self.simulation = simulation
        self.lock = threading.Lock()
        self.process = None
        self.stop_requested = False
        self.directory = tempfile.TemporaryDirectory(prefix="wendy-mavlink-viewer-")
        self.report = Path(self.directory.name)/"last-report.json"
        self.log = None

    def status(self):
        with self.lock:
            running = self.process is not None and self.process.poll() is None
            result = {"running": running, "stopping": running and self.stop_requested,
                      "exit_code": self.process.poll() if self.process is not None else None,
                      "report": None}
            if not running and self.report.exists():
                try:
                    with self.report.open() as stream:
                        encoded = stream.read(1024*1024+1)
                    if len(encoded) > 1024*1024:
                        raise ValueError("Report exceeds size limit")
                    report = json.loads(encoded, parse_constant=_reject_json_constant)
                    if not isinstance(report, dict):
                        raise ValueError("Report must be a JSON object")
                    result["report"] = {key: value for key, value in report.items() if key != "samples"}
                except (OSError, ValueError):
                    result["report"] = {"result": "failed", "error": "Client report is unreadable or malformed"}
            return result

    def start(self):
        with self.lock:
            if self.simulation.mavlink is None:
                raise ValueError("MAVLink mode is not enabled")
            if self.process is not None and self.process.poll() is None:
                raise ValueError("A swarm demo is already running")
            with self.simulation.lock:
                if any(v.armed for v in self.simulation.mavlink.vehicles) or self.simulation.sensors()[0][:, 2].max() > .08:
                    raise ValueError("All drones must be landed and disarmed before starting")
                # Reset only the grounded initial scene; every flight target is
                # subsequently delivered by the external MAVLink process.
                self.simulation.reset()
            if self.log is not None:
                self.log.close()
            self.report.unlink(missing_ok=True)
            self.log = (Path(self.directory.name)/"client.log").open("w")
            root = STATIC_ROOT.parents[1]
            try:
                self.process = subprocess.Popen([sys.executable, str(root/"tools/mavlink_swarm_demo.py"),
                    "--port", str(self.simulation.mavlink.address[1]), "--seconds", "30", "--report", str(self.report)],
                    cwd=root, stdin=subprocess.DEVNULL, stdout=self.log, stderr=subprocess.STDOUT)
            except OSError:
                self.log.close()
                self.log = None
                raise
            self.stop_requested = False

    def stop(self):
        with self.lock:
            if self.process is None or self.process.poll() is not None:
                raise ValueError("No viewer-owned swarm demo is running")
            if not self.stop_requested:
                # The client handles this as a LAND request and waits for
                # disarmed telemetry. Repeated clicks cannot interrupt landing.
                self.process.send_signal(signal.SIGINT)
                self.stop_requested = True

    def close(self):
        if self.process is not None and self.process.poll() is None:
            self.stop()
            try:
                self.process.wait(timeout=15.)
            except subprocess.TimeoutExpired:
                # Never force-kill an armed controller. Stopping the local
                # simulator is not a claim that flight completed successfully.
                return
        if self.log is not None:
            self.log.close()
        self.directory.cleanup()


class DemoServer(ThreadingHTTPServer):
    daemon_threads = True
    allow_reuse_address = True

    def __init__(self, address: tuple[str, int], simulation: Simulation) -> None:
        self.simulation = simulation
        self.scene = SceneAsset(simulation.model)
        self.stopping = threading.Event()
        self.swarm_demo = SwarmDemo(simulation)
        super().__init__(address, DemoHandler)

    def server_close(self):
        self.swarm_demo.close()
        super().server_close()


class DemoHandler(BaseHTTPRequestHandler):
    server: DemoServer
    protocol_version = "HTTP/1.1"

    def _headers(self, status: int, content_type: str, length: int | None = None,
                 extra: dict[str, str] | None = None) -> None:
        self.send_response(status)
        self.send_header("Content-Type", content_type)
        self.send_header("Cache-Control", "no-store")
        self.send_header("X-Content-Type-Options", "nosniff")
        for key, value in (extra or {}).items():
            self.send_header(key, value)
        if length is not None:
            self.send_header("Content-Length", str(length))
        self.end_headers()

    def _json(self, payload: dict, status: int = 200) -> None:
        body = json.dumps(payload, separators=(",", ":")).encode("utf-8")
        self._headers(status, "application/json", len(body))
        self.wfile.write(body)

    def do_GET(self) -> None:  # noqa: N802
        path = urlparse(self.path).path
        simulation = self.server.simulation
        if path in STATIC_FILES:
            name, content_type = STATIC_FILES[path]
            body = (STATIC_ROOT / name).read_bytes()
            self._headers(200, content_type, len(body))
            self.wfile.write(body)
            return
        if path in ("/api/health", "/api/status"):
            payload = simulation.status()
            if simulation.mavlink is not None:
                payload["swarmDemo"] = self.server.swarm_demo.status()
            self._json(payload, 200 if payload["ready"] else 503)
            return
        if path == "/api/scene":
            if "gzip" in self.headers.get("Accept-Encoding", ""):
                self._headers(200, "application/json", len(self.server.scene.gzip), {"Content-Encoding": "gzip"})
                self.wfile.write(self.server.scene.gzip)
            else:
                self._headers(200, "application/json", len(self.server.scene.json))
                self.wfile.write(self.server.scene.json)
            return
        if path == "/api/state":
            with simulation.lock:
                payload = simulation.snapshot()
            self._json(payload)
            return
        if path == "/api/stream":
            self._stream()
            return
        self.send_error(404)

    def do_POST(self) -> None:  # noqa: N802
        path = urlparse(self.path).path
        if path in ("/api/mavlink/start", "/api/mavlink/stop"):
            port = self.server.server_address[1]
            hosts = {f"127.0.0.1:{port}", f"localhost:{port}"}
            origins = {f"http://{host}" for host in hosts}
            if (not ipaddress.ip_address(self.client_address[0]).is_loopback
                    or self.headers.get("Host") not in hosts
                    or self.headers.get("Origin") not in origins | {None}):
                self.close_connection = True
                self._json({"error": "Swarm controls require a same-origin loopback request"}, 403)
                return
            try:
                length = int(self.headers.get("Content-Length", "0"))
                if not 0 <= length <= 128 or self.headers.get("Content-Type") != "application/json":
                    raise ValueError("Expected an empty JSON object")
                if json.loads(self.rfile.read(length) or b"{}") != {}:
                    raise ValueError("Swarm controls accept no arguments")
                if path.endswith("/start"):
                    self.server.swarm_demo.start()
                else:
                    self.server.swarm_demo.stop()
            except ValueError as error:
                self.close_connection = True
                self._json({"error": str(error)}, 409)
                return
            except OSError:
                self.close_connection = True
                message = "Could not launch the swarm controller" if path.endswith("/start") else "Could not signal the swarm controller to land"
                self._json({"error": message}, 503)
                return
            self._json(self.server.swarm_demo.status(), 202)
            return
        if path == "/api/reset":
            if self.server.simulation.mavlink is not None:
                self._json({"error": "Use Stop and land; the next Start resets the grounded scene"}, 409)
                return
            simulation = self.server.simulation
            with simulation.lock:
                simulation.reset()
            self._json({"ok": True})
            return
        self.send_error(404)

    def _stream(self) -> None:
        """Server-sent events: drone poses at 60 Hz, the wind grid at 15 Hz."""
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.send_header("Cache-Control", "no-store")
        self.send_header("X-Accel-Buffering", "no")
        self.end_headers()
        simulation = self.server.simulation
        period = 1.0 / STATE_HZ
        frame = 0
        next_due = time.monotonic()
        try:
            while not self.server.stopping.is_set():
                with simulation.lock:
                    state = simulation.snapshot()
                    wind = simulation.wind_grid() if frame % WIND_EVERY == 0 else None
                chunks = [b"event: state\ndata: ", json.dumps(state, separators=(",", ":")).encode(), b"\n\n"]
                if wind is not None:
                    chunks += [b"event: wind\ndata: ", json.dumps(wind, separators=(",", ":")).encode(), b"\n\n"]
                self.wfile.write(b"".join(chunks))
                self.wfile.flush()
                frame += 1
                next_due += period
                delay = next_due - time.monotonic()
                if delay > 0:
                    time.sleep(delay)
                else:
                    next_due = time.monotonic()
        except (BrokenPipeError, ConnectionResetError, ConnectionAbortedError):
            return

    def log_message(self, fmt: str, *args: object) -> None:
        if os.environ.get("DRONE_FORMATION_HTTP_LOG", "0") == "1":
            super().log_message(fmt, *args)


def main() -> None:
    # DRONE_FORMATION_SPEED > 1 fast-forwards the show (handy while tweaking the viewer).
    mavlink_port = os.environ.get("DRONE_FORMATION_MAVLINK_PORT")
    simulation = Simulation(realtime_speed=float(os.environ.get("DRONE_FORMATION_SPEED", "1")),
                            mavlink_bind=("127.0.0.1", int(mavlink_port)) if mavlink_port else None)
    simulation.start()
    server = DemoServer(("127.0.0.1" if mavlink_port else HOST, PORT), simulation)

    def shutdown(_signum: int, _frame: object) -> None:
        if server.stopping.is_set():
            return
        server.stopping.set()
        threading.Thread(target=server.shutdown, daemon=True).start()

    signal.signal(signal.SIGTERM, shutdown)
    signal.signal(signal.SIGINT, shutdown)
    status = simulation.status()
    print(f"MuJoCo {status['mujocoVersion']}: {status['drones']} Crazyflies, {status['physicsHz']} Hz physics", flush=True)
    print(f"Viewer on port {PORT}", flush=True)
    try:
        server.serve_forever(poll_interval=0.25)
    finally:
        server.server_close()
        simulation.close()


if __name__ == "__main__":
    main()
