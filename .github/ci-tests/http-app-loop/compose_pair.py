"""Prepare two independently addressable services using the existing HTTP fixture."""
import copy
import http.client
import json
from pathlib import Path
import socket
import subprocess
import sys
import time


def prepare_pair(project, web_port, sibling_port):
    compose = project / "compose.yml"
    config = json.loads(compose.read_text())
    services = config["services"]
    # Recheck both selected loopback addresses together before writing Compose.
    with socket.socket() as web, socket.socket() as sibling:
        web.bind(("127.0.0.1", web_port))
        sibling.bind(("127.0.0.1", sibling_port))
        ports = {"web": web_port, "sibling": sibling_port}
    services["sibling"] = copy.deepcopy(services["web"])
    for name, version in (("web", "1.0.0"), ("sibling", "sibling-v1")):
        services[name]["environment"] = {"E2E_HTTP_PORT": str(ports[name]), "E2E_HTTP_VERSION": version}
    compose.write_text(json.dumps(config))
    return ports


def task_ids(app, roles):
    lines = subprocess.check_output(
        ["ctr", "--address", "/run/containerd/containerd.sock", "-n", "default", "tasks", "list"],
        text=True, timeout=5).splitlines()
    if not lines or lines[0].split() != ["TASK", "PID", "STATUS"]:
        raise ValueError("missing ctr task table")
    owned = {}
    for line in lines[1:]:
        name, pid, state = line.split()
        if name == app:
            raise ValueError(f"unexpected ungrouped task: {name}")
        if name.startswith(app + "_"):
            role = name[len(app) + 1:]
            if state != "RUNNING" or int(pid) <= 1 or role in owned:
                raise ValueError(f"invalid task: {line}")
            owned[role] = int(pid)
    if owned.keys() != set(roles) or len(set(owned.values())) != len(roles):
        raise ValueError(f"wrong tasks for {app}: {owned}")
    return owned


def read_service(app, port):
    # A detached cycle acknowledges container start before Python accepts HTTP.
    deadline = time.monotonic() + 10
    while True:
        conn = http.client.HTTPConnection("127.0.0.1", port, timeout=2)
        try:
            conn.request("GET", "/ready")
            response = conn.getresponse()
            if response.status != 200:
                raise RuntimeError(f"HTTP {response.status} on port {port}")
            data = json.loads(response.read())
            if data["app"] != app:
                raise RuntimeError(f"unexpected app on port {port}")
            return data
        except ConnectionRefusedError:
            if time.monotonic() >= deadline:
                raise
            time.sleep(0.2)
        finally:
            conn.close()


if __name__ == "__main__":
    prepare_pair(Path(sys.argv[1]), int(sys.argv[2]), int(sys.argv[3]))
