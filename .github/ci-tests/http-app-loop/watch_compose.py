"""Drive one detached watch process for the managed Linux HTTP scenario."""
import json
import os
from pathlib import Path
import signal
import subprocess
import sys
import tempfile
import time

# The harness uses isolated Python (-I). Import only from the checked-in fixture directory.
sys.path.insert(0, str(Path(__file__).resolve().parent))
from compose_pair import prepare_pair, read_service
from owned_process import owned_process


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


def run(project, web_port, sibling_port, command):
    ports = prepare_pair(project, web_port, sibling_port)
    compose = project / "compose.yml"
    config = json.loads(compose.read_text())
    services = config["services"]

    # Keep the replacement source and watcher output outside the fsnotify tree.
    with tempfile.TemporaryDirectory(dir=project.parent) as work:
        transcript = Path(work) / "watch.log"
        with owned_process(command, transcript) as watcher:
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
    run(Path(sys.argv[1]), int(sys.argv[2]), int(sys.argv[3]), sys.argv[4:])
