"""Drive one detached watch process for the managed Linux HTTP scenario."""
import copy
from contextlib import contextmanager
import ctypes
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


def validate_cycles(log, before_signal, after_signal):
    # Classify whole lines by their starting offset, even if SIGINT arrived
    # halfway through a write. Only the CLI's shutdown acknowledgement can
    # attribute a subsequent cancellation diagnostic to our own interrupt.
    events = []
    stopping = False
    cancellation = False
    offset = 0
    for raw in log.splitlines(keepends=True):
        interrupted = offset >= before_signal
        definitely_after_signal = offset >= after_signal
        offset += len(raw)
        line = raw.decode(errors="replace").strip()
        if "✗ deploy failed:" in line:
            if definitely_after_signal and stopping and not cancellation and line in (
                "✗ deploy failed: context canceled (still watching)",
                "✗ deploy failed: rpc error: code = Canceled desc = context canceled (still watching)",
            ):
                cancellation = True
            else:
                raise RuntimeError(f"watch reported a failed deploy: {line}")
        elif "watch error:" in line:
            raise RuntimeError(line)
        elif line == "Stopping watch.":
            if not interrupted:
                raise RuntimeError("watch stopped before the requested interrupt")
            stopping = True
        elif line == "↻ change detected — redeploying..." or line.startswith("✓ redeployed in "):
            if interrupted:
                raise RuntimeError(f"unexpected deploy while stopping: {line}")
            events.append("start" if line.startswith("↻") else "success")
    if events != ["start", "success", "start", "success"]:
        raise RuntimeError(f"expected the initial deploy and one edit, observed {events}")


def drain_group(watcher):
    # On Linux the driver adopts orphaned grandchildren. Reap only members of
    # this private group after Popen has collected the leader's exit status.
    def group_exists():
        if watcher.poll() is not None:
            try:
                while os.waitpid(-watcher.pid, os.WNOHANG)[0]:
                    pass
            except ChildProcessError:
                pass
        try:
            os.killpg(watcher.pid, 0)
        except ProcessLookupError:
            return False
        return True

    for sig, grace in ((signal.SIGINT, 2), (signal.SIGTERM, 2), (signal.SIGKILL, 5)):
        if not group_exists():
            return
        print(f"Cleaning watch group {watcher.pid} with {sig.name}", file=sys.stderr, flush=True)
        try:
            os.killpg(watcher.pid, sig)
        except ProcessLookupError:
            continue
        deadline = time.monotonic() + grace
        while time.monotonic() < deadline:
            if not group_exists():
                return
            time.sleep(0.05)
    if group_exists():
        raise RuntimeError(f"watch group {watcher.pid} survived SIGKILL")


@contextmanager
def owned_watcher(command, transcript):
    if sys.platform == "linux":
        # PR_SET_CHILD_SUBREAPER lets us wait for orphans even under a minimal PID 1.
        libc = ctypes.CDLL(None, use_errno=True)
        if libc.prctl(36, 1, 0, 0, 0) != 0:
            raise OSError(ctypes.get_errno(), "cannot supervise watch descendants")
    interrupted = None
    active = False

    def terminate(signum, _frame):
        nonlocal interrupted
        if interrupted is None:
            interrupted = signum
            if active:
                raise SystemExit(128 + signum)

    watcher = None
    previous = {sig: signal.signal(sig, terminate) for sig in (signal.SIGTERM, signal.SIGINT)}
    try:
        with transcript.open("wb") as output:
            watcher = subprocess.Popen(command, start_new_session=True, stdin=subprocess.DEVNULL,
                                       stdout=output, stderr=subprocess.STDOUT)
            active = True
            if interrupted is not None:
                raise SystemExit(128 + interrupted)
            yield watcher
    finally:
        active = False
        try:
            if watcher is not None:
                drain_group(watcher)
        finally:
            for sig, handler in previous.items():
                signal.signal(sig, handler)
            if transcript.exists():
                sys.stderr.write(transcript.read_text(errors="replace"))
    if interrupted is not None:
        raise SystemExit(128 + interrupted)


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
        with owned_watcher(command, transcript) as watcher:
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
            before_signal = transcript.stat().st_size
            watcher.send_signal(signal.SIGINT)
            after_signal = transcript.stat().st_size
            print(f"Sent SIGINT to watch PID {watcher.pid}; transcript offsets {before_signal}..{after_signal}",
                  file=sys.stderr, flush=True)
            if watcher.wait(timeout=10) != 0:
                raise RuntimeError(f"watch interrupt returned {watcher.returncode}")
        # All writers in the owned group have exited, so this is the final transcript.
        log = transcript.read_bytes()
        validate_cycles(log, before_signal, after_signal)
        stopped = snapshot(project.name, ports)
        print(json.dumps(dict(before=before, updated=updated, afterInterrupt=stopped, ports=ports)))


if __name__ == "__main__":
    run(Path(sys.argv[1]), int(sys.argv[2]), sys.argv[3:])
