"""Drive one detached watch process for the managed Linux HTTP scenario."""
import copy
import http.client
import json
import os
from pathlib import Path
import signal
import socket
import subprocess
import sys
import tempfile
import time


def wait_for_deploy(watcher, transcript, cycle):
    deadline = time.monotonic() + 90
    while time.monotonic() < deadline:
        if watcher.poll() is not None:
            raise RuntimeError(f"watch exited before deploy {cycle}: {watcher.returncode}")
        output = transcript.read_text(errors="replace")
        if "✗ deploy failed:" in output:
            raise RuntimeError(f"watch reported a failed deploy in cycle {cycle}")
        if output.count("✓ redeployed in ") >= cycle:
            return
        time.sleep(0.2)
    raise TimeoutError(f"watch did not complete deploy {cycle}")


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


def snapshot(app, ports):
    tasks = subprocess.check_output(
        ["ctr", "--address", "/run/containerd/containerd.sock", "-n", "default", "tasks", "list"],
        text=True, timeout=5,
    )
    pids = {}
    for row in tasks.splitlines()[1:]:
        name, pid, state = row.split()
        if state == "RUNNING":
            pids[name] = int(pid)
    observed = {
        name: {"pid": pids[f"{app}_{name}"], "http": read_service(app, port)}
        for name, port in ports.items()
    }
    print(json.dumps(observed), file=sys.stderr, flush=True)
    return observed


def run(project, web_port, command):
    compose = project / "compose.yml"
    config = json.loads(compose.read_text())
    services = config["services"]
    # Reserve both addresses while choosing a distinct free port for the sibling.
    with socket.socket() as web, socket.socket() as sibling:
        web.bind(("127.0.0.1", web_port))
        sibling.bind(("127.0.0.1", 0))
        ports = {"web": web_port, "sibling": sibling.getsockname()[1]}
    services["sibling"] = copy.deepcopy(services["web"])
    for name, version in (("web", "1.0.0"), ("sibling", "sibling-v1")):
        services[name]["environment"] = {"E2E_HTTP_PORT": str(ports[name]), "E2E_HTTP_VERSION": version}
    compose.write_text(json.dumps(config))

    # Keep the replacement source and watcher output outside the fsnotify tree.
    with tempfile.TemporaryDirectory(dir=project.parent) as work:
        transcript = Path(work) / "watch.log"
        with transcript.open("wb") as output:
            watcher = subprocess.Popen(command, stdin=subprocess.DEVNULL, stdout=output, stderr=subprocess.STDOUT)
            try:
                wait_for_deploy(watcher, transcript, 1)
                before = snapshot(project.name, ports)
                services["web"]["environment"]["E2E_HTTP_VERSION"] = "2.0.0"
                edit = Path(work) / "compose.yml"
                edit.write_text(json.dumps(config))
                os.replace(edit, compose)
                wait_for_deploy(watcher, transcript, 2)
                updated = snapshot(project.name, ports)
                if watcher.poll() is not None:
                    raise RuntimeError("watch exited before the requested interrupt")
                watcher.send_signal(signal.SIGINT)
                if watcher.wait(timeout=10) != 0:
                    raise RuntimeError(f"watch interrupt returned {watcher.returncode}")
                stopped = snapshot(project.name, ports)
                print(json.dumps(dict(before=before, updated=updated, afterInterrupt=stopped, ports=ports)))
            finally:
                if watcher.poll() is None:
                    watcher.send_signal(signal.SIGINT)
                    try:
                        watcher.wait(timeout=10)
                    except subprocess.TimeoutExpired:
                        print("Forcing cleanup of the unresponsive watch process", file=sys.stderr)
                        watcher.kill()
                        watcher.wait(timeout=5)
                sys.stderr.write(transcript.read_text(errors="replace"))


if __name__ == "__main__":
    run(Path(sys.argv[1]), int(sys.argv[2]), sys.argv[3:])
