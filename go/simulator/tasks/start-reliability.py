#!/usr/bin/env python3
"""Own four isolated G1 worlds and one durable reliability matrix invocation.

Run inside the staged G1 image after sourcing both ROS setup scripts. A unique
G1_RELIABILITY_BATCH_ID is required. Existing batches are served read-only;
neither an app restart nor an operator Stop grants another matrix invocation.
"""

import gzip
import hashlib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import re
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import threading
import time
from urllib.parse import urlsplit
from urllib.request import Request, urlopen


WORKERS = 4
BASE_PORT = 18940
REPORT_PORT = 18939
READINESS_SECONDS = 120
STOP_GRACE_SECONDS = 35
WORKDIR = Path("/opt/wendy-g1")
EPISODES = Path("/episodes")


def atomic_json(path, value):
    temporary = path.with_suffix(path.suffix + ".tmp")
    with temporary.open("w") as target:
        json.dump(value, target, indent=2, allow_nan=False)
        target.write("\n")
        target.flush()
        os.fsync(target.fileno())
    temporary.replace(path)


def read_json(path):
    try:
        return json.loads(path.read_text())
    except (OSError, ValueError):
        return None


def request_json(url, payload=None, timeout=2):
    request = Request(url, headers={"X-Twin-Task": "1"})
    if payload is not None:
        request.data = json.dumps(payload).encode()
        request.add_header("Content-Type", "application/json")
    with urlopen(request, timeout=timeout) as response:
        return json.load(response)


def owns_listener(pid, port):
    """Verify Linux socket ownership before querying or stopping a worker.

    A ready response from an unrelated process occupying the expected port is
    never sufficient. Workbench creates its HTTP listener in its own process.
    """
    try:
        inodes = set()
        for line in Path("/proc/net/tcp").read_text().splitlines()[1:]:
            fields = line.split()
            address, encoded_port = fields[1].split(":")
            if (int(encoded_port, 16) == port and fields[3] == "0A"
                    and address == "0100007F"):
                inodes.add("socket:[" + fields[9] + "]")
        for fd in Path(f"/proc/{pid}/fd").iterdir():
            try:
                if os.readlink(fd) in inodes:
                    return True
            except OSError:
                continue  # Another worker thread may close a descriptor.
        return False
    except (OSError, ValueError, IndexError):
        return False


def ready_world(status, twin, room):
    ros = status.get("ros") or {}
    samples = ros.get("samples") or {}
    age = status.get("metrics", {}).get("physics_age_ms")
    return (
        status.get("simulation") is True and status.get("robot") == "g1"
        and status.get("healthy") is True and status.get("ready") is True
        and status.get("armed") is False and status.get("mode") == "standing"
        and status.get("vm_name", "") == "" and not status.get("error")
        and isinstance(age, (int, float)) and 0 <= age < 500
        and ros.get("running") is True and ros.get("fresh") is True
        and all(samples.get(topic, 0) > 0 for topic in ("imu", "joints", "odom", "scan"))
        and twin.get("robot") == "g1" and twin.get("busy") is False
        and not twin.get("recording")
        and twin.get("room", {}).get("archive") == room["archive"]
        and twin.get("room", {}).get("revision") == room["revision"]
    )


class Reports(BaseHTTPRequestHandler):
    """Fixed allowlist; no file browser, task controls, or camera polling."""

    def log_message(self, *_):
        pass

    def send_json(self, status, value):
        payload = (json.dumps(value, allow_nan=False) + "\n").encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(payload)))
        self.send_header("Cache-Control", "no-store")
        self.end_headers()
        self.wfile.write(payload)

    def do_GET(self):
        path = urlsplit(self.path).path
        root = self.server.batch
        if path == "/status":
            return self.send_json(200, {
                "batch_id": root.name,
                "read_only_reopen": self.server.read_only_reopen,
                "supervisor": read_json(root / "supervisor.json"),
                "matrix": read_json(root / "matrix/status.json"),
            })
        if path == "/result":
            result = read_json(root / "matrix/result.json")
            return self.send_json(200 if result is not None else 404,
                                  result if result is not None else {"error": "No final report yet"})
        if path == "/diagnostics.tar.gz":
            from diagnostic_export import inventory, write_archive
            try:
                manifest = inventory(root)
            except (OSError, ValueError, KeyError) as exc:
                return self.send_json(409, {"error": str(exc)})
            self.send_response(200)
            self.send_header("Content-Type", "application/gzip")
            self.send_header("Cache-Control", "no-store")
            self.send_header("Connection", "close")
            self.end_headers()
            self.close_connection = True
            return write_archive(root, self.wfile, manifest)
        filename = None
        if path == "/results.gz":
            filename = "combined-results.jsonl"
        match = re.fullmatch(r"/worker([0-3])\.jsonl\.gz", path)
        if match:
            filename = f"worker-{int(match[1]):02d}.jsonl"
        if filename is None:
            return self.send_json(404, {"error": "Unknown report"})
        source = root / "matrix" / filename
        try:
            stream = source.open("rb")
        except OSError:
            return self.send_json(404, {"error": "No result rows yet"})
        with stream:
            # Snapshot the current length and emit only complete JSONL records.
            remaining = os.fstat(stream.fileno()).st_size
            self.send_response(200)
            self.send_header("Content-Type", "application/gzip")
            self.send_header("Content-Disposition", f'attachment; filename="{filename}.gz"')
            self.send_header("Cache-Control", "no-store")
            self.send_header("Connection", "close")
            self.end_headers()
            with gzip.GzipFile(fileobj=self.wfile, mode="wb", mtime=0) as target:
                while remaining:
                    line = stream.readline(remaining)
                    remaining -= len(line)
                    if not line or not line.endswith(b"\n"):
                        break
                    target.write(line)


class Supervisor:
    def __init__(self, batch, stop):
        self.batch = batch
        self.stop = stop
        self.children = []
        self.worlds = []
        self.sessions = []
        self.runner = None
        self.state = {"batch_id": batch.name, "state": "starting",
                      "started_unix": time.time(), "workers": [], "errors": []}

    def update(self, **fields):
        self.state.update(fields, updated_unix=time.time())
        atomic_json(self.batch / "supervisor.json", self.state)

    def spawn(self, argv, env, name):
        log = (self.batch / f"{name}.log").open("ab", buffering=0)
        try:
            process = subprocess.Popen(argv, cwd=WORKDIR, env=env,
                                       stdin=subprocess.DEVNULL, stdout=log,
                                       stderr=subprocess.STDOUT, start_new_session=True)
        finally:
            log.close()
        self.children.append((name, process))
        return process

    def start_worlds(self, room):
        for index in range(WORKERS):
            if self.stop.is_set():
                raise InterruptedError("Batch stopped before startup completed")
            directory = self.batch / f"world-{index}"
            store = directory / room["archive"]
            store.mkdir(parents=True)
            shutil.copyfile(WORKDIR / "seed-items.json", store / "items.json")
            session = Path(tempfile.mkdtemp(prefix=f"g1-batch-{index}-"))
            self.sessions.append(session)
            env = dict(os.environ)
            env.pop("G1_VM_NAME", None)
            env.update({
                "TWIN_ROBOT": "g1", "TWIN_HOST": "127.0.0.1",
                "TWIN_PORT": str(BASE_PORT + index),
                "TWIN_EPISODE_DIR": str(directory),
                "TWIN_FOXGLOVE_PORT": str(18765 + index),
                "ROS_DOMAIN_ID": str(141 + index), "ROS_LOCALHOST_ONLY": "0",
                "RMW_IMPLEMENTATION": "rmw_cyclonedds_cpp",
                "CYCLONEDDS_URI": "file:///opt/task-cyclone.xml",
                "G1_COMMAND_SOCKET": str(session / "ingress.sock"),
                "G1_ROS": "1", "G1_NATIVE": "1", "GOMAXPROCS": "2",
                "LP_NUM_THREADS": "1", "OPENBLAS_NUM_THREADS": "1",
                "OMP_NUM_THREADS": "1", "MUJOCO_GL": "osmesa",
                "PYTHONUNBUFFERED": "1", "PYTHONDONTWRITEBYTECODE": "1",
            })
            # Fail before launching anything onto an occupied worker endpoint.
            for port in (BASE_PORT + index, 18765 + index):
                with socket.socket() as probe:
                    probe.bind(("127.0.0.1", port))
            self.spawn(["ros2", "run", "g1_command_ingress", "g1_command_ingress"],
                       env, f"world-{index}-ingress")
            self.spawn(["ros2", "run", "foxglove_bridge", "foxglove_bridge", "--ros-args",
                        "-p", f"port:={18765 + index}", "-p", "address:=127.0.0.1",
                        "-p", "capabilities:=[connectionGraph]"], env, f"world-{index}-foxglove")
            process = self.spawn([sys.executable, "workbench.py"], env, f"world-{index}")
            self.worlds.append({"index": index, "process": process,
                                "url": f"http://127.0.0.1:{BASE_PORT + index}"})
            self.state["workers"].append({"index": index, "pid": process.pid,
                                           "port": BASE_PORT + index,
                                           "ros_domain_id": 141 + index,
                                           "episode_directory": str(directory)})
            self.update()

    def check_children(self):
        for name, process in self.children:
            if process is not self.runner and process.poll() is not None:
                raise RuntimeError(f"{name} exited with code {process.returncode}")

    def wait_ready(self, room):
        deadline = time.monotonic() + READINESS_SECONDS
        waiting = {world["index"] for world in self.worlds}
        while waiting and time.monotonic() < deadline:
            if self.stop.is_set():
                raise InterruptedError("Batch stopped during readiness checks")
            self.check_children()
            for world in self.worlds:
                if time.monotonic() >= deadline:
                    break
                if world["index"] not in waiting:
                    continue
                if not owns_listener(world["process"].pid, BASE_PORT + world["index"]):
                    continue
                try:
                    status = request_json(world["url"] + "/api/status",
                                          timeout=max(.01, min(2, deadline - time.monotonic())))
                    if time.monotonic() >= deadline:
                        break
                    twin = request_json(world["url"] + "/api/twin",
                                        timeout=max(.01, min(2, deadline - time.monotonic())))
                    if ready_world(status, twin, room):
                        waiting.remove(world["index"])
                except (OSError, ValueError):
                    continue
            self.stop.wait(.5)
        if waiting:
            raise RuntimeError(f"Workers did not become ready within {READINESS_SECONDS}s: {sorted(waiting)}")

    def run(self):
        room = json.loads((WORKDIR / "room.json").read_text())
        if not re.fullmatch(r"[a-f0-9]{64}", room["archive"]):
            raise ValueError("Invalid room archive directory")
        deadline = int(os.environ.get("G1_RELIABILITY_DEADLINE_SECONDS", "30000"))
        if not 60 <= deadline <= 30000:
            raise ValueError("G1_RELIABILITY_DEADLINE_SECONDS must be between 60 and 30000")
        sources = {name: hashlib.sha256((WORKDIR / name).read_bytes()).hexdigest()
                   for name in ("scene.json", "room.json", "seed-items.json",
                                "reliability-matrix.json", "reliability_batch.py",
                                "native-localizer", "native_sources.json",
                                "localization_sources.json")}
        self.update(room_archive=room["archive"], room_revision=room["revision"],
                    inputs_sha256=sources, deadline_seconds=deadline)
        self.start_worlds(room)
        self.wait_ready(room)
        if self.stop.is_set():
            raise InterruptedError("Batch stopped before matrix invocation")
        self.runner = self.spawn([
            sys.executable, "reliability_batch.py", "reliability-matrix.json",
            "--output", str(self.batch / "matrix"), "--urls",
            *[world["url"] for world in self.worlds], "--deadline-seconds", str(deadline),
        ], dict(os.environ), "matrix")
        self.update(state="running", runner_pid=self.runner.pid)
        expires = time.monotonic() + deadline + STOP_GRACE_SECONDS
        while self.runner.poll() is None:
            if self.stop.is_set():
                raise InterruptedError("Batch stopped by signal")
            if time.monotonic() > expires:
                raise TimeoutError("Matrix exceeded its bounded runtime")
            self.check_children()
            self.update()
            self.stop.wait(2)
        code = self.runner.returncode
        result = read_json(self.batch / "matrix/result.json")
        complete = isinstance(result, dict) and result.get("complete") is True
        state = ("complete" if code in (0, 1) and complete else
                 "stopped" if code == 130 else "failed")
        self.update(state=state, runner_exit_code=code, finished_unix=time.time())

    def cleanup(self):
        # The runner first revokes only its accepted episode IDs. Keep physics
        # and ROS alive while it records that cancellation and final results.
        if self.runner is not None and self.runner.poll() is None:
            self.runner.send_signal(signal.SIGTERM)
            try:
                self.runner.wait(timeout=STOP_GRACE_SECONDS)
            except subprocess.TimeoutExpired:
                pass
        for world in self.worlds:
            process = world["process"]
            if process.poll() is None and owns_listener(process.pid, BASE_PORT + world["index"]):
                try:
                    request_json(world["url"] + "/tasks/stop", {})
                except (OSError, ValueError):
                    pass
        # Every subprocess was launched in a new session. Include descendants
        # even if a wrapper process has already exited; never kill by name.
        for _, process in self.children:
            try:
                os.killpg(process.pid, signal.SIGTERM)
            except ProcessLookupError:
                pass
        expires = time.monotonic() + 5
        for _, process in self.children:
            try:
                process.wait(timeout=max(0, expires - time.monotonic()))
            except subprocess.TimeoutExpired:
                pass
        for _, process in self.children:
            try:
                os.killpg(process.pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
        for session in self.sessions:
            shutil.rmtree(session, ignore_errors=True)
        self.update(worlds_stopped=True)


def main():
    name = os.environ.get("G1_RELIABILITY_BATCH_ID", "")
    if not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9_-]{0,79}", name):
        raise ValueError("Set an explicit unique G1_RELIABILITY_BATCH_ID (letters, digits, _ or -)")
    batch = EPISODES / name
    server = ThreadingHTTPServer(("127.0.0.1", REPORT_PORT), Reports)
    server.daemon_threads = True
    server.batch = batch
    try:
        batch.mkdir(parents=True, exist_ok=False)
        existing = False
    except FileExistsError:
        existing = True
    server.read_only_reopen = existing
    stop = threading.Event()
    for signum in (signal.SIGTERM, signal.SIGINT):
        signal.signal(signum, lambda *_: stop.set())
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        if existing:
            print(f"Serving saved batch {name}; refusing automatic repeat", flush=True)
        else:
            supervisor = Supervisor(batch, stop)
            try:
                supervisor.run()
            except Exception as exc:
                supervisor.state["errors"].append(f"{type(exc).__name__}: {exc}")
                supervisor.update(state="stopped" if stop.is_set() else "failed",
                                  finished_unix=time.time())
            finally:
                supervisor.cleanup()
        # Completed/failed batches retain only the read-only report service.
        while not stop.wait(1):
            pass
    finally:
        server.shutdown()
        server.server_close()
        thread.join(timeout=3)


if __name__ == "__main__":
    main()
