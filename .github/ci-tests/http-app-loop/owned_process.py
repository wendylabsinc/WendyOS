"""Bounded supervision of a real CLI process and its private process group."""
from contextlib import contextmanager, nullcontext
import ctypes
import os
import signal
import subprocess
import sys
import time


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
        print(f"Cleaning owned process group {watcher.pid} with {sig.name}", file=sys.stderr, flush=True)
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
        raise RuntimeError(f"process group {watcher.pid} survived SIGKILL")


@contextmanager
def owned_process(command, transcript=None, *, terminal=None, env=None, stderr=subprocess.STDOUT):
    if sys.platform == "linux":
        # PR_SET_CHILD_SUBREAPER lets us wait for orphans even under a minimal PID 1.
        libc = ctypes.CDLL(None, use_errno=True)
        if libc.prctl(36, 1, 0, 0, 0) != 0:
            raise OSError(ctypes.get_errno(), "cannot supervise child processes")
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
        with (transcript.open("wb") if terminal is None else nullcontext(terminal)) as output:
            watcher = subprocess.Popen(
                command, start_new_session=True, env=env,
                stdin=subprocess.DEVNULL if terminal is None else terminal,
                stdout=output, stderr=stderr,
            )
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
            if terminal is None and transcript.exists():
                sys.stderr.write(transcript.read_text(errors="replace"))
    if interrupted is not None:
        raise SystemExit(128 + interrupted)
