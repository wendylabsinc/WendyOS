"""Diagnose one serving app through the public CLI's interactive container shell."""
from contextlib import contextmanager
import hashlib
import json
import os
from pathlib import Path
import re
import sys
from tempfile import TemporaryDirectory
import termios
import time
import uuid

sys.path.insert(0, str(Path(__file__).resolve().parent))
from compose_build_args import start_ticks
from dashboard_terminal import terminal
from inspect_top import ctr, require
from runtime_dashboard import task_pids


@contextmanager
def attach_environment():
    # A successful interactive command can offer to install shell completions.
    # Dismiss that preference for this CLI alone in the isolated scenario HOME.
    with TemporaryDirectory(dir=Path.home()) as config:
        Path(config, "config.json").write_text('{"completionPromptDismissed":true}')
        yield dict(os.environ, WENDY_CONFIG_DIR=config, WENDY_RUN_NO_CLOUD_FALLBACK="1")


def observe_size(term, rows, columns, previous=None):
    # The SIGWINCH frame and keyboard input travel independently. Read the
    # actual remote size again only if the shell still sees the previous size.
    deadline = min(term.deadline, time.monotonic() + 8)
    while time.monotonic() < deadline:
        tag = "winsize-" + uuid.uuid4().hex[:12]
        term.send(f"printf '\\n{tag} '; stty size\r".encode())
        pattern = re.compile(re.escape(tag) + r" (\d+) (\d+)")

        def current(lines):
            return next((m.groups() for line in lines if (m := pattern.fullmatch(line.rstrip()))), None)

        value = tuple(map(int, term.until("remote window size", current, seconds=deadline-time.monotonic())))
        if value == (rows, columns):
            return
        require(value == previous, f"remote terminal dimensions {value}")
        # Pace read-only probes if the resize has not reached the remote PTY.
        time.sleep(min(0.1, max(0, deadline - time.monotonic())))
    raise TimeoutError("remote terminal resize")


def diagnose(term, app):
    term.until("raw local terminal", lambda _: not termios.tcgetattr(term.slave)[3] & termios.ICANON)
    term.send(b"""trap 'printf "\\nCLOSED %s\\n" "$WENDY_APP_ID"' 0\r""")
    term.send(b"test -t 0 && test -t 1 && test -t 2 && printf '\\nTTY %s\\n' \"$WENDY_APP_ID\"\r")
    term.until("attached app and three remote TTYs", lambda lines: "TTY " + app in [s.rstrip() for s in lines])
    observe_size(term, 22, 360)
    nonce = uuid.uuid4().hex
    digest = hashlib.sha256(nonce.encode()).hexdigest()
    term.send(b"printf '\\nINPUT %s\\n' \"$WENDY_APP_ID\"; IFS= read -r value; printf %s \"$value\" | sha256sum\r")
    term.until("remote shell reading stdin", lambda lines: "INPUT " + app in [s.rstrip() for s in lines])
    term.send(nonce.encode() + b"\r")
    term.until("remote digest", lambda lines: digest + "  -" in [s.rstrip() for s in lines])
    term.resize(117, 37)
    observe_size(term, 37, 117, previous=(22, 360))
    require(("CLOSED " + app).encode() not in term.output.splitlines() and term.proc.poll() is None,
            "remote shell exited before EOF")
    return dict(nonce=nonce, digest=digest)


def main(app, instance, recording):
    task = app + "_web"
    pid = task_pids()[task]
    ticks = start_ticks(pid)
    before = ctr("tasks", "ps", task)
    require(before[0].split() == ["PID", "INFO"] and [int(r.split()[0]) for r in before[1:]] == [pid],
            f"unexpected app processes before attach: {before}")
    path = Path(recording) / "device-attach.pty"
    # BusyBox ash's line editor can consume typed bytes after a cursor-position
    # reply. With echo off, ash reads canonical input directly from the real PTY.
    command = ["wendy", "--device", "127.0.0.1:50051", "device", "attach", app, "--",
               "/bin/sh", "-c", "stty -echo && exec /bin/sh -i"]
    with attach_environment() as env, terminal(command, env, path, exit_keys=b"\x04") as term:
        result = diagnose(term, app)
    require(term.output.splitlines().count(("CLOSED " + app).encode()) == 1, "missing remote shell exit")
    require(ctr("tasks", "ps", task) == before, "attached process survived EOF")
    require(task_pids()[task] == pid and start_ticks(pid) == ticks, "serving app process changed")
    print("Attach receipt " + json.dumps(dict(result, app=app, instance=instance, taskPID=pid,
                                              taskStart=ticks, cliPID=term.proc.pid, exit=term.proc.returncode)))


if __name__ == "__main__":
    main(*sys.argv[1:])
