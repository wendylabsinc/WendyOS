"""Run two owned camera episodes within one managed CLI/Agent scenario."""
import contextlib
import hashlib
import json
import os
from pathlib import Path
import re
import runpy
import selectors
import signal
import stat
import subprocess
import sys
import time

sys.path.insert(0, str(Path(__file__).resolve().parent))
from camera_episode import PIXELS_SHA256, SOURCE, verify_pair
from episode_download import load, require

PACKET = Path("/home/ai.guest/e2e-camera-qualify-20261130")
FEED = [sys.executable, "-BI", str(PACKET / "v4l2-feed.py")]
PINS = {"packet.sha256": "60fe71db8139016fe6eba1623d903ae5b41b81f4c30487ca4e597af51c7ce1c9",
        "v4l2-feed.py": "df9dcceb32408b91e2c097a58b70ae2b0b807e6067eea60900c787dfb198a74c",
        "observe-capture.py": "17eb96e1eeb163170e83acc6fbed9680bfd67543177554391137da334f026d88",
        "pixels.py": PIXELS_SHA256}
NODE = Path("/dev/video63")


interrupted = None


def interrupt(signum, _frame):
    global interrupted
    interrupted = signum


def check_signal():
    if interrupted is not None:
        raise InterruptedError(f"camera scenario received signal {interrupted}")


def store(path, value):
    with path.open("x") as f:
        json.dump(value, f, indent=2)


def event(work, **value):
    with (work / "events.jsonl").open("a") as f:
        print(json.dumps(dict(monotonic=time.monotonic(), **value)), file=f)


def birth(pid):
    return int(Path(f"/proc/{pid}/stat").read_text().rsplit(")", 1)[1].split()[19])


def binding():
    env = os.environ
    require(env["WENDY_E2E_DEVICE_ADDRESS"] == "127.0.0.1:50051" and
            not any(env.get(k) for k in ("WENDY_AGENT_SOCKET", "WENDY_E2E_CLI_ADDRESS", "WENDY_E2E_AGENT_ADDRESS")),
            "expected a direct local managed Agent")
    run = Path(env["WENDY_E2E_RUN_DIR"]).resolve(strict=True)
    repo = Path(__file__).resolve().parents[3]
    verify = runpy.run_path(str(repo / ".github/ci-tests/http-app-loop/verify_managed_agent.py"))
    pid, sockets = verify["verify_target"](run, Path(env["WENDY_E2E_AGENT_BIN_DIR"]))
    # Reject a foreign listener on the CLI's successor port as well.
    for table in (Path("/proc/net/tcp"), Path("/proc/net/tcp6")):
        if table.exists():
            for row in table.read_text().splitlines()[1:]:
                f = row.split()
                if f[3] == "0A" and int(f[1].split(":")[1], 16) == 50052:
                    require("socket:[" + f[9] + "]" in sockets, "foreign successor listener")
    private = run / "managed-agent/config/episodes"
    require(private.resolve(strict=True) == private and
            os.fsencode("WENDY_DATA_DIR=" + str(private)) in Path(f"/proc/{pid}/environ").read_bytes().split(b"\0"),
            "unexpected episode store")
    info = PACKET.lstat()
    require(PACKET.resolve(strict=True) == PACKET and stat.S_ISDIR(info.st_mode) and
            (info.st_uid, stat.S_IMODE(info.st_mode)) == (0, 0o700), "unexpected packet directory")
    for name, digest in PINS.items():
        path = PACKET / name
        require(stat.S_ISREG(path.lstat().st_mode) and hashlib.sha256(path.read_bytes()).hexdigest() == digest,
                f"incorrect camera fixture: {name}")
    observer = runpy.run_path(str(PACKET / "observe-capture.py"))
    observer["open_readback"] = runpy.run_path(str(PACKET / "v4l2-feed.py"))["opened"]
    journal = PACKET / "camera-owner.json"
    info = journal.lstat()
    require(stat.S_ISREG(info.st_mode) and (info.st_uid, stat.S_IMODE(info.st_mode)) == (0, 0o600), "unexpected owner journal")
    owner = load(journal)
    device = NODE.lstat()
    require(stat.S_ISCHR(device.st_mode) and re.fullmatch(r"WdyCam[0-9a-f]{8}", owner["label"]) and
            owner["boot"] == Path("/proc/sys/kernel/random/boot_id").read_text().strip() and
            owner["moduleSHA256"] == "ea0cfa81ed5b3b823b3388b8134a6cef15838a094b0281df13ae9bc96fa39b47" and
            owner["sysDev"] == f"{os.major(device.st_rdev)}:{os.minor(device.st_rdev)}" and
            owner["label"] == Path("/sys/class/video4linux/video63/name").read_text().strip(), "camera owner mismatch")
    return dict(agent=pid, agentBirth=birth(pid), nodeInode=device.st_ino, **owner), observer


def holders():
    """Identify each process by PID and birth tick, including unshared thread fd tables."""
    dev = NODE.lstat().st_rdev
    found = set()
    for proc in Path("/proc").iterdir():
        if not proc.name.isdecimal():
            continue
        pid = int(proc.name)
        try:
            start = birth(pid)
            threads = list((proc / "task").iterdir())
        except (FileNotFoundError, ProcessLookupError):
            continue
        for thread in threads:
            try:
                fds = list((thread / "fd").iterdir())
            except (FileNotFoundError, ProcessLookupError):
                continue
            for fd in fds:
                try:
                    s = fd.stat()
                    if stat.S_ISCHR(s.st_mode) and s.st_rdev == dev:
                        require(birth(pid) == start, "camera holder changed identity")
                        found.add((pid, start))
                except (FileNotFoundError, ProcessLookupError):
                    continue
    return found


def only_holders(work, expected, releasing=()):
    deadline = time.monotonic() + 7
    while True:
        check_signal()
        seen = holders()
        require(expected <= seen <= expected.union(releasing), f"unexpected holders: {seen}, expected {expected}")
        if seen == expected:
            event(work, holders=sorted(seen))
            return
        require(time.monotonic() < deadline, f"capture still held: {seen}")
        time.sleep(.1)


def command(work, args, *, cwd=None, seconds=12):
    # The external deadline also bounds guest children if the controller is interrupted.
    check_signal()
    p = subprocess.run(["timeout", "--kill-after=2s", f"{seconds}s", *args], cwd=cwd, stdin=subprocess.DEVNULL,
                       stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=seconds + 4)
    event(work, command=list(map(str, args)), status=p.returncode, stderr=p.stderr.decode(errors="replace"),
          stdout=p.stdout.decode(errors="replace"))
    check_signal()
    require(p.returncode == 0, f"{args}: exit {p.returncode}")
    return p.stdout


def data(work, *args, cwd=None):
    cli = Path(os.environ["WENDY_E2E_CLI_BIN_DIR"]) / "wendy"
    # Camera startup can wait up to 20 seconds for the first encoded sample.
    argv = [cli, "--device", "127.0.0.1:50051", "--json", "data", *args]
    return json.loads(command(work, argv, cwd=cwd, seconds=25 if args[0] == "record" else 12))


@contextlib.contextmanager
def feeder(work, label):
    with (work / "writer.stderr").open("xb") as err:
        p = subprocess.Popen([*FEED, "phase-feed", label], stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=err)
        try:
            with selectors.DefaultSelector() as sel:
                sel.register(p.stdout, selectors.EVENT_READ)
                require(sel.select(5), "writer readiness timed out")
                ready = os.read(p.stdout.fileno(), 512)
                event(work, writerPID=p.pid, readiness=ready.decode(errors="replace"))
                require(json.loads(ready) == {"firstWrite": 153600}, "incorrect writer readiness")
            yield p
            p.stdin.close()
            require(p.wait(timeout=3) == 0, "writer failed to finish phase 3")
        finally:
            # This feeder has no children. EOF or its own alarm bounds it even on parent death.
            try:
                if not p.stdin.closed:
                    p.stdin.close()
            finally:
                try:
                    p.wait(timeout=3)
                except subprocess.TimeoutExpired:
                    p.kill()
                    p.wait(timeout=2)
                p.stdout.close()
                event(work, writerPID=p.pid, exit=p.returncode)


def observe_pixels(read, classify, phase, seconds=6):
    deadline = time.monotonic() + seconds
    seen = {}
    while time.monotonic() < deadline:
        check_signal()
        try:
            frame = read()
        except BlockingIOError:
            time.sleep(.02)
            continue
        require(len(frame) == 153600, "incomplete camera readback")
        (actual, toggle), digest = classify("raw", frame)
        require(actual <= phase and (not seen or actual == phase), "future or regressing raw phase")
        if actual == phase:
            seen[toggle] = digest
            if set(seen) == {0, 1}:
                return seen
    raise TimeoutError(f"camera did not expose both phase {phase} patterns")


def raw_evidence(work, phase, writer_id, label, observer):
    # 0.15.4's nonblocking read returns one buffer's bytesused or EAGAIN.
    # Use the frozen opener's QUERYCAP, driver, node and label checks.
    fd = observer["open_readback"](os.O_RDONLY | os.O_NONBLOCK, label)
    try:
        only_holders(work, {writer_id, (os.getpid(), birth(os.getpid()))})
        seen = observe_pixels(lambda: os.read(fd, 153600), observer["tag_frame"], phase)
        event(work, observedPhase=phase, rawSHA256=seen)
    finally:
        os.close(fd)
    only_holders(work, {writer_id})


def advance(work, writer, phase, writer_id, label, observer):
    require(writer.poll() is None, "writer exited before phase transition")
    writer.stdin.write(str(phase).encode())
    writer.stdin.flush()
    event(work, requestedPhase=phase)
    raw_evidence(work, phase, writer_id, label, observer)


def inventory(work):
    rows = data(work, "episodes")
    return rows["episodes"], rows["in_progress"]


def stop_owned(work, name, episode_id):
    _, active = inventory(work)
    require(len(active) == 1 and active[0]["id"] == episode_id and active[0]["name"] == name and
            active[0]["state"] == "recording" and active[0].get("sources") == [SOURCE], "unexpected recording at stop")
    sealed = data(work, "stop")
    require((sealed["id"], sealed["name"], sealed["state"]) == (episode_id, name, "complete"), "wrong stop receipt")


def record(work, name, writer_id, owner, observer):
    dest = work / name
    dest.mkdir()
    listing = data(work, "sources", "--kind", "camera")
    store(dest / "sources.json", listing)
    cam, = listing["sources"]
    require((cam["id"], cam["name"], cam["kind"], cam["healthy"]) == (SOURCE, owner["label"], "camera", True),
            "wrong camera at recording start")
    # An ambiguous start still leaves a unique, baseline-absent name for the after hook.
    store(dest / "intent.json", {"name": name})
    started = data(work, "record", "--name", name, "--source", SOURCE)
    store(dest / "start.json", started)
    ident = started["id"]
    require(re.fullmatch(r"[a-zA-Z0-9-]+", ident) and started["name"] == name and started["state"] == "recording",
            "wrong start receipt")
    p, start = observer["producer_identity"](owner["agent"])
    producer = (int(p), int(start))
    only_holders(work, {writer_id, producer})
    # Accumulate several input toggles. Only the subsequent decode establishes capture success.
    time.sleep(2)
    only_holders(work, {writer_id, producer})
    stop_owned(work, name, ident)
    only_holders(work, {writer_id}, {producer})
    final, active = inventory(work)
    require(not active and [(r["id"], r["name"], r["state"]) for r in final if r["id"] == ident]
            == [(ident, name, "complete")], "episode did not finalize")
    store(dest / "inspected.json", data(work, "inspect", ident))
    store(dest / "download.json", data(work, "download", ident, "--output", "complete", cwd=dest))
    return dest, ident, name


def capture(work, owner, observer):
    observer["run"]("idle")
    with feeder(work, owner["label"]) as writer:
        writer_id = (writer.pid, birth(writer.pid))
        only_holders(work, {writer_id})
        fmt = json.loads(command(work, [*FEED, "inspect", owner["label"]]))
        require(fmt == {"fourcc": "YUYV", "width": 320, "height": 240, "discrete": True}, "unexpected capture format")
        probe = json.loads(command(work, [*FEED, "native-probe", owner["label"]]))
        require(probe["nativeH264S_FMT"] in ("EINVAL", "normalized to YUYV"), "unexpected native capture capability")
        raw_evidence(work, 0, writer_id, owner["label"], observer)
        first = record(work, work.name + "-first", writer_id, owner, observer)
        for phase in (1, 2):
            advance(work, writer, phase, writer_id, owner["label"], observer)
        second = record(work, work.name + "-second", writer_id, owner, observer)
        advance(work, writer, 3, writer_id, owner["label"], observer)
    observer["run"]("idle")
    pair = verify_pair(first, second, owner["label"], owner["boot"], PACKET / "pixels.py")
    check_signal()
    store(work / "verified.json", pair)
    print(json.dumps(pair))


def cleanup(work):
    names = {work.name + suffix for suffix in ("-first", "-second") if (work / (work.name + suffix) / "intent.json").is_file()}
    def owned(row):
        name, ident = row["name"], row["id"]
        require(name in names and re.fullmatch(r"[a-zA-Z0-9-]+", ident), "unowned episode during cleanup")
        receipt = work / name / "start.json"
        if receipt.exists():
            require(load(receipt)["id"] == ident, "owned episode ID differs from start")
    final, active = inventory(work)
    require(len(active) <= 1 and len({r["name"] for r in final + active}) == len(final + active), "ambiguous episode inventory")
    for row in final + active:
        owned(row)
    if active:
        row = active[0]
        if row["state"] == "recording":
            stop_owned(work, row["name"], row["id"])
        deadline = time.monotonic() + 25
        final, active = inventory(work)
        while active:
            require(len(active) == 1 and (active[0]["id"], active[0]["name"]) == (row["id"], row["name"])
                    and active[0]["state"] in ("sealing", "draining"), "unexpected capture during cleanup")
            require(time.monotonic() < deadline, "owned episode did not finish sealing")
            time.sleep(.25)
            final, active = inventory(work)
    for row in final:
        owned(row)
        result = data(work, "delete", "--force", row["id"])
        require(result["deleted"] is True and result["episode"]["id"] == row["id"]
                and result["episode"]["name"] == row["name"], "wrong deletion receipt")
    require(inventory(work) == ([], []), "private episode inventory did not return to baseline")


def run(phase, name):
    require(re.fullmatch(r"e2e-camera-[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}", name), "invalid attempt name")
    work = Path(os.environ["WENDY_E2E_RUN_DIR"]).resolve(strict=True) / name
    marker = work / "armed.json"
    owner, observer = binding()
    if phase == "before":
        work.mkdir(mode=0o700)
        observer["run"]("idle")
        require(inventory(work) == ([], []), "private episode store must start empty")
        store(marker, owner)
        return
    require(load(marker) == owner, "managed Agent or camera changed")
    try:
        if phase == "capture":
            for sig in (signal.SIGTERM, signal.SIGHUP, signal.SIGINT):
                signal.signal(sig, interrupt)
            capture(work, owner, observer)
        elif phase == "after":
            try:
                cleanup(work)
            finally:
                observer["run"]("idle")
            store(work / "cleanup.json", {"episodes": [], "holders": [], "owner": owner})
        else:
            raise ValueError(phase)
    except Exception as exc:
        event(work, failedPhase=phase, error=repr(exc))
        raise
    event(work, completedPhase=phase)


if __name__ == "__main__":
    run(*sys.argv[1:])
