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
import stat
import struct
import subprocess
import sys
import termios
import time
import uuid

STATE = pathlib.Path("authoring-state.json")
ANSI = re.compile(rb"\x1b(?:\[[0-?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\))")
QUERIES = re.compile(rb"\x1b\]11;\?(?:\x07|\x1b\\)|\x1b\[6n")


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


def group_exists(pid):
    try:
        os.killpg(pid, 0)
        return True
    except ProcessLookupError:
        return False


class Terminal:
    def __init__(self, argv, cwd, receipt, timeout=40):
        self.receipt = pathlib.Path(receipt)
        self.deadline = time.monotonic() + timeout
        self.started = time.monotonic()
        self.output = bytearray()
        self.query_tail = b""
        self.cursor = 0
        self.exit = None
        self.timed_out = False
        self.steps = 0
        self.identity = None
        self.group_gone = False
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
                   "groupGone": self.group_gone,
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
            if not chunk and seconds:
                time.sleep(min(seconds, 0.01))
            # Answer only the terminal capabilities the actual CLI requests.
            # Queries can straddle reads; never wait for a UI timeout to reply.
            self.query_tail += chunk
            consumed = 0
            for query in QUERIES.finditer(self.query_tail):
                reply = (b"\x1b[1;1R" if query[0] == b"\x1b[6n"
                         else b"\x1b]11;rgb:0000/0000/0000\x07")
                os.write(self.master, reply)
                consumed = query.end()
            self.query_tail = self.query_tail[consumed:][-32:]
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
                # A leader can exit with readable bytes still in the PTY.
                self.drain()
                visible = ANSI.sub(b"", bytes(self.output[self.cursor:])).decode("utf-8", "replace")
                if all(token in visible for token in tokens):
                    self.cursor = len(self.output)
                    return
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
        self.drain()

    def drain(self):
        while select.select([self.master], [], [], 0)[0]:
            size = len(self.output)
            self.read(0)
            if len(self.output) == size:  # EOF/EIO is permanently readable.
                break

    def close(self):
        def stop(signum):
            try:
                os.killpg(self.pid, signum)
            except ProcessLookupError:
                # Cancellation can arrive before the forked child calls setsid.
                if self.poll() is None:
                    os.kill(self.pid, signum)
        try:
            if self.poll() is None or group_exists(self.pid):
                stop(signal.SIGTERM)
                deadline = time.monotonic() + 2
                while (self.poll() is None or group_exists(self.pid)) and time.monotonic() < deadline:
                    time.sleep(0.02)
                if self.poll() is None or group_exists(self.pid):
                    stop(signal.SIGKILL)
                    deadline = time.monotonic() + 2
                    while (self.poll() is None or group_exists(self.pid)) and time.monotonic() < deadline:
                        time.sleep(0.02)
            if self.exit is None:
                raise RuntimeError(f"PTY child {self.pid} could not be reaped")
            self.group_gone = not group_exists(self.pid)
            if not self.group_gone:
                raise RuntimeError(f"PTY process group {self.pid} survived cleanup")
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
        # A second cancellation must not interrupt bounded process-group cleanup.
        for signum in previous:
            signal.signal(signum, signal.SIG_IGN)
        try:
            if terminal is not None:
                terminal.close()
        finally:
            for signum, handler in previous.items():
                signal.signal(signum, handler)
    print("\nPTY_RESULT " + terminal.receipt.read_text())


def private_config(home):
    """Reject shared/redirected paths before changing any fixture state."""
    directory = home / ".wendy"
    config = directory / "config.json"
    for path, is_directory in ((home, True), (directory, True), (config, False)):
        try:
            metadata = path.lstat()
        except FileNotFoundError:
            continue
        regular = stat.S_ISDIR(metadata.st_mode) if is_directory else stat.S_ISREG(metadata.st_mode)
        if (not regular or metadata.st_uid != os.getuid()
                or stat.S_IMODE(metadata.st_mode) & 0o022
                or (not is_directory and metadata.st_nlink != 1)):
            raise RuntimeError("Authoring fixture requires owned, unlinked config paths without shared write access")
    return config


def prepare(kind):
    home = pathlib.Path(os.environ["HOME"])
    config = private_config(home)
    home = home.resolve()
    assert pathlib.Path.cwd().resolve() == home / "work", "requires scenario-owned HOME/work"
    assert not STATE.exists(), "stale authoring state needs cleanup"
    assert kind in ("init", "services"), "unknown authoring fixture"
    root = pathlib.Path.cwd() / ("project-authoring-" + uuid.uuid4().hex)
    root.mkdir(mode=0o700)
    metadata = None
    if config.exists():
        metadata = {"mode": stat.S_IMODE(config.stat().st_mode),
                    "sha256": hashlib.sha256(config.read_bytes()).hexdigest()}
        backup = root / "config.backup"
        with os.fdopen(os.open(backup, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600), "wb") as writer:
            writer.write(config.read_bytes())
    state = {"root": str(root), "appId": root.name, "configBefore": metadata}
    write_json(STATE, state)
    config.parent.mkdir(mode=0o700, exist_ok=True)
    flags = os.O_WRONLY | os.O_TRUNC | os.O_NOFOLLOW
    if metadata is None:
        flags |= os.O_CREAT | os.O_EXCL
    with os.fdopen(os.open(config, flags, 0o600), "w") as writer:
        json.dump({"completionPromptDismissed": True, "analytics": {"enabled": False}}, writer)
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
    # Inspect the opened inode before reading any content. NOFOLLOW rejects
    # symlinks; NONBLOCK prevents a substituted FIFO from blocking observation.
    with os.fdopen(os.open(manifest, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK), "rb") as reader:
        metadata = os.fstat(reader.fileno())
        if (not stat.S_ISREG(metadata.st_mode) or metadata.st_uid != os.getuid()
                or metadata.st_nlink != 1):
            raise RuntimeError("Refusing manifest observation: requires an owned single-link regular file")
        data = reader.read()
    files = {p.relative_to(project).as_posix(): file_metadata(p)
             for p in project.rglob("*") if p != manifest}
    # Reuse the checked descriptor's contents/metadata instead of reopening it.
    files["wendy.json"] = {"mode": stat.S_IMODE(metadata.st_mode), "uid": metadata.st_uid,
                           "type": "file", "links": metadata.st_nlink,
                           "sha256": hashlib.sha256(data).hexdigest()}
    print(json.dumps({"bytes": data.decode(), "manifest": json.loads(data),
          "mode": stat.S_IMODE(metadata.st_mode), "files": files}))


def file_metadata(path):
    metadata = path.lstat()
    mode = metadata.st_mode
    value = {"mode": stat.S_IMODE(mode), "uid": metadata.st_uid}
    if stat.S_ISLNK(mode):
        value.update(type="symlink", target=os.readlink(path))
    elif stat.S_ISREG(mode):
        value.update(type="file", links=metadata.st_nlink,
                     sha256=hashlib.sha256(path.read_bytes()).hexdigest())
    elif stat.S_ISDIR(mode):
        value.update(type="directory")
    else:
        raise RuntimeError(f"unexpected file type: {path}")
    return value


def cleanup():
    if not STATE.exists():
        return
    state = json.loads(STATE.read_text())
    root = pathlib.Path(state["root"])
    assert root.parent == pathlib.Path.cwd() and root.name.startswith("project-authoring-")
    failures = []
    for path in root.glob("*.process.json"):
        receipt = json.loads(path.read_text())
        if receipt["reaped"] and receipt.get("groupGone"):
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
        failures.append(f"terminal group {pid} lacked a reaping/group-gone receipt")
    config = private_config(pathlib.Path(os.environ["HOME"]))
    if state["configBefore"] is None:
        config.unlink(missing_ok=True)
    else:
        backup = root / "config.backup"
        assert hashlib.sha256(backup.read_bytes()).hexdigest() == state["configBefore"]["sha256"]
        config.write_bytes(backup.read_bytes())
        os.chmod(config, state["configBefore"]["mode"])
    shutil.rmtree(root)
    STATE.unlink()
    if failures:
        raise RuntimeError("; ".join(failures))
    print("Authoring fixture removed; all terminal leaders reaped and process groups gone.")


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
