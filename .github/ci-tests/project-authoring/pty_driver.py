"""Bounded POSIX terminal input for the project-authoring Swift specs.

The session PTY API captures output but has no prompt/input callback. This driver
supplies that narrow seam; the only product process it starts is the real CLI.
"""
import errno
import fcntl
import hashlib
import json
import os
import pathlib
import pty
import re
import select
import shutil
import signal
import struct
import subprocess
import sys
import termios
import time
import uuid

STATE = pathlib.Path("authoring-state.json")
ANSI = re.compile(rb"\x1b(?:\[[0-?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\))")


def write_json(path, value):
    path = pathlib.Path(path)
    temporary = path.with_suffix(path.suffix + ".tmp")
    temporary.write_text(json.dumps(value, indent=2) + "\n")
    temporary.replace(path)


def birth(pid):
    result = subprocess.run(
        ["ps", "-p", str(pid), "-o", "lstart="], capture_output=True, text=True, timeout=3
    )
    return result.stdout.strip() if result.returncode == 0 else None


class Terminal:
    def __init__(self, argv, cwd, receipt, timeout=40):
        self.receipt = pathlib.Path(receipt)
        self.deadline = time.monotonic() + timeout
        self.started = time.monotonic()
        self.output = bytearray()
        self.cursor = 0
        self.exit = None
        self.timed_out = False
        self.steps = 0
        self.identity = None
        self.master, slave = pty.openpty()
        fcntl.ioctl(slave, termios.TIOCSWINSZ, struct.pack("HHHH", 44, 140, 0, 0))
        try:
            self.pid = os.fork()
        except BaseException:
            os.close(slave)
            os.close(self.master)
            raise
        if self.pid == 0:
            try:
                os.close(self.master)
                os.setsid()
                fcntl.ioctl(slave, termios.TIOCSCTTY, 0)
                for fd in (0, 1, 2):
                    os.dup2(slave, fd)
                if slave > 2:
                    os.close(slave)
                os.chdir(cwd)
                env = dict(os.environ)
                env.pop("CI", None)
                env.update(TERM="xterm-256color", NO_COLOR="1", COLORFGBG="15;0",
                           WENDY_ANALYTICS="false", WENDY_NO_UPDATE_CHECK="1",
                           WENDY_CONFIG_DIR=str(pathlib.Path(env["HOME"]) / ".wendy"))
                os.execvpe(argv[0], argv, env)
            except BaseException as error:
                os.write(2, ("PTY child exec failed: " + str(error)).encode())
                os._exit(127)
        os.close(slave)
        os.set_blocking(self.master, False)
        try:
            self.identity = birth(self.pid)
            self.save()
        except BaseException:
            self.close()
            raise

    def save(self):
        write_json(self.receipt, {"pid": self.pid, "birth": self.identity,
                   "exit": self.exit, "reaped": self.exit is not None,
                   "timedOut": self.timed_out, "steps": self.steps,
                   "elapsed": round(time.monotonic() - self.started, 3)})

    def poll(self):
        if self.exit is None:
            pid, status = os.waitpid(self.pid, os.WNOHANG)
            if pid:
                self.exit = os.waitstatus_to_exitcode(status)
        return self.exit

    def read(self, seconds=0.05):
        if select.select([self.master], [], [], seconds)[0]:
            try:
                chunk = os.read(self.master, 65536)
            except OSError as error:
                if error.errno != errno.EIO:
                    raise
                chunk = b""
            self.output.extend(chunk)
            sys.stdout.buffer.write(chunk)
            sys.stdout.buffer.flush()
            if len(self.output) > 2 * 1024 * 1024:
                raise RuntimeError("PTY output exceeded 2 MiB")
        self.poll()

    def expect(self, expected, seconds=8):
        tokens = expected if isinstance(expected, list) else [expected]
        deadline = min(self.deadline, time.monotonic() + seconds)
        while True:
            # Search only output received after the previous interaction. ANSI
            # removal is for matching; the recording keeps the actual bytes.
            visible = ANSI.sub(b"", bytes(self.output[self.cursor:])).decode("utf-8", "replace")
            if all(token in visible for token in tokens):
                self.cursor = len(self.output)
                return
            if self.poll() is not None:
                raise RuntimeError(f"CLI exited {self.exit} before prompt {expected!r}")
            if time.monotonic() >= deadline:
                self.timed_out = True
                raise TimeoutError(f"PTY deadline waiting for {expected!r}")
            self.read()

    def send(self, keys):
        os.write(self.master, keys.encode())
        self.steps += 1

    def finish(self):
        while self.poll() is None:
            if time.monotonic() >= self.deadline:
                self.timed_out = True
                raise TimeoutError("PTY deadline waiting for actual CLI exit")
            self.read()
        self.read(0)

    def close(self):
        def stop(signum):
            try:
                os.killpg(self.pid, signum)
            except ProcessLookupError:
                # Cancellation can arrive before the forked child calls setsid.
                if self.poll() is None:
                    os.kill(self.pid, signum)
        try:
            if self.poll() is None:
                stop(signal.SIGTERM)
                deadline = time.monotonic() + 2
                while self.poll() is None and time.monotonic() < deadline:
                    self.read()
                if self.poll() is None:
                    stop(signal.SIGKILL)
                    deadline = time.monotonic() + 2
                    while self.poll() is None and time.monotonic() < deadline:
                        self.read()
            if self.exit is None:
                raise RuntimeError(f"PTY child {self.pid} could not be reaped")
        finally:
            os.close(self.master)
            self.save()


def drive(plan_path):
    plan = json.loads(pathlib.Path(plan_path).read_text())
    terminal = None
    previous = {}
    def interrupt(signum, frame):
        raise InterruptedError(f"PTY driver received signal {signum}")
    try:
        for signum in (signal.SIGTERM, signal.SIGINT):
            previous[signum] = signal.signal(signum, interrupt)
        terminal = Terminal(plan["argv"], plan["cwd"], plan["receipt"])
        for step in plan["steps"]:
            terminal.expect(step["expect"])
            if "send" in step:
                terminal.send(step["send"])
        terminal.finish()
        if terminal.exit != 0:
            raise RuntimeError(f"CLI exited {terminal.exit}, expected 0")
    finally:
        if terminal is not None:
            terminal.close()
        for signum, handler in previous.items():
            signal.signal(signum, handler)
    print("\nPTY_RESULT " + terminal.receipt.read_text())


def prepare(kind):
    home = pathlib.Path(os.environ["HOME"]).resolve()
    assert pathlib.Path.cwd().resolve() == home / "work", "requires scenario-owned HOME/work"
    assert not STATE.exists(), "stale authoring state needs cleanup"
    root = pathlib.Path.cwd() / ("project-authoring-" + uuid.uuid4().hex)
    root.mkdir()
    config = home / ".wendy/config.json"
    state = {"root": str(root), "appId": root.name,
             "configBefore": config.read_text() if config.exists() else None}
    write_json(STATE, state)
    config.parent.mkdir(exist_ok=True)
    config.write_text(json.dumps({"completionPromptDismissed": True, "analytics": {"enabled": False}}))
    project = root / "project"
    if kind == "services":
        shutil.copytree(pathlib.Path(__file__).resolve().parent.parent / "python-multiservice", project)
        manifest = project / "wendy.json"
        text = manifest.read_text().replace("sh.wendy.ci.python-multiservice", root.name)
        data = json.loads(text)
        data["future"] = {"keep": "user content", "counter": 9007199254740993}
        manifest.write_text(json.dumps(data, indent=4) + "\n")
        os.chmod(manifest, 0o640)
    else:
        project.mkdir()
    print(json.dumps(state))


def observe(project):
    project = pathlib.Path(project)
    manifest = project / "wendy.json"
    data = manifest.read_bytes()
    print(json.dumps({"bytes": data.decode(), "manifest": json.loads(data),
          "mode": manifest.stat().st_mode & 0o777,
          "files": {p.relative_to(project).as_posix(): hashlib.sha256(p.read_bytes()).hexdigest()
                    for p in project.rglob("*") if p.is_file()}}))


def cleanup():
    if not STATE.exists():
        return
    state = json.loads(STATE.read_text())
    root = pathlib.Path(state["root"])
    assert root.parent == pathlib.Path.cwd() and root.name.startswith("project-authoring-")
    failures = []
    for path in root.glob("*.process.json"):
        receipt = json.loads(path.read_text())
        if receipt["reaped"]:
            continue
        pid = receipt["pid"]
        identity = birth(pid)
        if identity and identity == receipt["birth"] and os.getpgid(pid) == pid:
            os.killpg(pid, signal.SIGTERM)
            deadline = time.monotonic() + 2
            while birth(pid) and time.monotonic() < deadline:
                time.sleep(0.05)
            if birth(pid) == identity:
                os.killpg(pid, signal.SIGKILL)
        failures.append(f"terminal child {pid} lacked a reaping receipt")
    config = pathlib.Path(os.environ["HOME"]) / ".wendy/config.json"
    if state["configBefore"] is None:
        config.unlink(missing_ok=True)
    else:
        config.write_text(state["configBefore"])
    shutil.rmtree(root)
    STATE.unlink()
    if failures:
        raise RuntimeError("; ".join(failures))
    print("Authoring fixture removed; all terminal children reaped.")


if __name__ == "__main__":
    command = sys.argv[1]
    if command == "prepare":
        prepare(sys.argv[2])
    elif command == "drive":
        drive(sys.argv[2])
    elif command == "observe":
        observe(sys.argv[2])
    elif command == "cleanup":
        cleanup()
    else:
        raise ValueError(command)
