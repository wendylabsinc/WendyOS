"""Shared managed target, signal handling and child cleanup for the private IP-camera fixture."""
import contextlib
import ctypes
import os
from pathlib import Path
import re
import signal
import subprocess
import time


def require(condition, message):
    if not condition:
        raise RuntimeError(message)


interrupted = False


def interrupt(signum, frame):
    # Defer unwinding until the child being spawned has an installed cleanup.
    global interrupted
    interrupted = True


def check_signal():
    if interrupted:
        raise InterruptedError("media capture interrupted")


@contextlib.contextmanager
def child(args, **kwargs):
    check_signal()
    parent = os.getpid()
    prctl = ctypes.CDLL(None).prctl

    def stop_if_orphaned():
        # Linux PR_SET_PDEATHSIG also covers abrupt loss of this single-threaded driver.
        if prctl(1, signal.SIGKILL, 0, 0, 0) != 0 or os.getppid() != parent:
            os._exit(125)

    proc = subprocess.Popen(args, start_new_session=True, preexec_fn=stop_if_orphaned, **kwargs)
    try:
        yield proc
    finally:
        # Reap the group even when the leader has already exited.
        for sig in (signal.SIGTERM, signal.SIGKILL):
            try:
                os.killpg(proc.pid, sig)
            except ProcessLookupError:
                break
            deadline = time.monotonic() + 2
            while time.monotonic() < deadline:
                proc.poll()
                try:
                    os.killpg(proc.pid, 0)
                except ProcessLookupError:
                    break
                time.sleep(0.025)
        proc.wait(timeout=2)
        if proc.stdout:
            proc.stdout.close()
        try:
            os.killpg(proc.pid, 0)
        except ProcessLookupError:
            pass
        else:
            raise RuntimeError(f"child process group {proc.pid} survived cleanup")


def managed_target():
    env = os.environ
    address = env["WENDY_E2E_DEVICE_ADDRESS"]
    require(re.fullmatch(r"127\.0\.0\.1:[0-9]{1,5}", address)
            and not any(env.get(k) for k in ("WENDY_AGENT_SOCKET", "WENDY_E2E_CLI_ADDRESS",
                                             "WENDY_E2E_AGENT_ADDRESS")), "expected local managed target")
    pid = int((Path(env["WENDY_E2E_RUN_DIR"]) / "managed-agent/pid").read_text())
    agent = Path("/proc") / str(pid)
    require((agent / "exe").samefile(Path(env["WENDY_E2E_AGENT_BIN_DIR"]) / "wendy-agent"),
            "expected this attempt's managed Agent")
    # An unrelated process on the requested port must never receive a media request.
    listeners = set()
    port = int(address.split(":")[1])
    for table in (Path("/proc/net/tcp"), Path("/proc/net/tcp6")):
        if table.exists():
            for line in table.read_text().splitlines()[1:]:
                fields = line.split()
                if fields[3] == "0A" and int(fields[1].split(":")[1], 16) == port:
                    listeners.add(f"socket:[{fields[9]}]")
    sockets = set()
    for fd in (agent / "fd").iterdir():
        # An unrelated short-lived connection can close during enumeration.
        try:
            sockets.add(os.readlink(fd))
        except FileNotFoundError:
            continue
    require(listeners and listeners <= sockets, "managed Agent does not own the target listener")
    return [str(Path(env["WENDY_E2E_CLI_BIN_DIR"]) / "wendy"), "--device", address, "--json",
            "device", "audio"], pid
