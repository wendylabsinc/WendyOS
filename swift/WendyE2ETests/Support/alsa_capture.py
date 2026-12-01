"""Exercise device audio through a managed local Agent and one owned snd-aloop cable."""
import contextlib
import ctypes
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import selectors
import signal
import struct
import subprocess
import sys
import tempfile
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


def output(args):
    with child(args, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE) as proc:
        data, _ = proc.communicate(timeout=12)
        require(proc.returncode == 0, f"{args[0]} inventory exited {proc.returncode}")
        return data


def owned_card():
    name = os.environ["WENDY_E2E_ALOOP_CARD"]
    require(re.fullmatch(r"WdyE2E[0-9a-f]{8}", name), "invalid owned card ID")
    cards = list(Path("/sys/class/sound").glob("card[0-9]*"))
    require(len(cards) == 1 and (cards[0] / "id").read_text().strip() == name,
            "expected only the allocated loopback card")
    card = cards[0]
    require((card / "device/driver/module").resolve(strict=True) == Path("/sys/module/snd_aloop"),
            "wrong ALSA driver")
    pcm = Path("/proc/asound") / card.name
    for side in ("pcm0p", "pcm1c"):
        require([p.name for p in (pcm / side).glob("sub*")] == ["sub0"],
                "expected one exclusively owned substream")
    return name, int(card.name.removeprefix("card")), pcm


def idle(pcm, wait=0):
    deadline = time.monotonic() + wait
    for side in ("pcm0p", "pcm1c"):
        while (pcm / side / "sub0/status").read_text().strip() != "closed":
            check_signal()
            require(time.monotonic() < deadline, f"{side} still open")
            time.sleep(0.025)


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


def input_id(cli, name, card):
    rows = json.loads(output(cli + ["list"]))
    ids = set()
    capture = None
    for tool, direction in (("aplay", 2), ("arecord", 1)):
        devices = re.findall(rf"^card {card}: {name} \[.*?\], device (\d+):",
                             output(["/usr/bin/" + tool, "-l"]).decode(), re.MULTILINE)
        require(sorted(devices) == ["0", "1"], f"incomplete {tool} loopback inventory")
        for device in devices:
            endpoint = f"plughw:{card},{device}"
            matches = [r for r in rows if r.get("name") == endpoint and r.get("type") == direction]
            require(len(matches) == 1, f"expected one CLI row for {endpoint} direction {direction}")
            row = matches[0]
            require(type(row["id"]) is int and row["id"] > 0 and row["id"] not in ids,
                    "endpoint has a missing or duplicate ID")
            require(row["description"].startswith(name + " ["), "endpoint has wrong card identity")
            ids.add(row["id"])
            if direction == 1 and device == "1":
                capture = row["id"]
    require(len(rows) == len(ids), "unexpected audio endpoints on dedicated loopback guest")
    return capture


def check_pcm(data, period):
    require(len(data) % 2 == 0, "partial s16le sample on stdout")
    # ALSA can supply initial silence before its first playback period.
    pos = 0
    while data[pos:pos + 2] == b"\0\0":
        pos += 2
    samples = data[pos:]
    require(len(samples) >= 8192 and pos <= 32000, "insufficient known PCM after startup silence")
    offset = (period * 2).find(samples[:len(period)])
    require(offset >= 0 and offset % 2 == 0, "unexpected s16le sequence or byte alignment")
    expected = period * (2 + len(samples) // len(period))
    require(samples == expected[offset:offset + len(samples)], "corrupt PCM or text mixed into stdout")
    return len(samples) // 2


def capture(cli, agent_pid, device, card, pcm, period):
    play = pcm / "pcm0p/sub0/status"
    record = pcm / "pcm1c/sub0"
    with tempfile.TemporaryFile() as source, tempfile.TemporaryFile() as diagnostics:
        source.write(period * (32000 * 25 // len(period)))
        source.seek(0)
        writer_args = ["/usr/bin/aplay", "-q", "-D", f"hw:{card},0,0", "-t", "raw", "-f", "S16_LE",
                       "-r", "16000", "-c", "1"]
        with child(writer_args, stdin=source) as writer:
            deadline = time.monotonic() + 4
            while not re.search(rf"^owner_pid\s*:\s*{writer.pid}$", play.read_text(), re.M):
                check_signal()
                require(writer.poll() is None and time.monotonic() < deadline, "ALSA writer did not open")
                time.sleep(0.025)
            args = cli + ["listen", "--id", str(device), "--sample-rate", "16000", "--channels", "1",
                          "--stdout", "--non-interactive"]
            with child(args, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=diagnostics) as listener:
                data = bytearray()
                deadline = time.monotonic() + 12
                with selectors.DefaultSelector() as selector:
                    selector.register(listener.stdout, selectors.EVENT_READ)
                    while len(data) < 40960:
                        check_signal()
                        require(time.monotonic() < deadline, "audio stream deadline exceeded")
                        if selector.select(0.2):
                            chunk = os.read(listener.stdout.fileno(), 8192)
                            require(chunk, "audio stream ended before cancellation")
                            data.extend(chunk)
                owner = re.search(r"^owner_pid\s*:\s*(\d+)$", (record / "status").read_text(), re.M)
                require(owner, "capture endpoint has no owner")
                recorder = Path("/proc") / owner[1]
                require((recorder / "exe").samefile("/usr/bin/arecord")
                        and re.search(rf"^PPid:\s*{agent_pid}$", (recorder / "status").read_text(), re.M),
                        "managed Agent did not own the ALSA recorder")
                params = (record / "hw_params").read_text().splitlines()
                require("format: S16_LE" in params and "channels: 1" in params
                        and any(p.split()[:2] == ["rate:", "16000"] for p in params),
                        "unexpected capture format")
                require(writer.poll() is None and listener.poll() is None, "stream exited before Ctrl+C")
                listener.send_signal(signal.SIGINT)
                tail, _ = listener.communicate(timeout=4)
                data.extend(tail)
                diagnostics.seek(0)
                lines = diagnostics.read().splitlines()
                require(b"Streaming audio (Ctrl+C to stop)..." in lines, "missing stderr stream diagnostic")
                if listener.returncode == 0:
                    require(not any(line.startswith(b'{"error":') for line in lines),
                            "CLI reported an error despite a successful exit")
                else:
                    require(listener.returncode == 1 and lines
                            and json.loads(lines[-1])["error"]["code"] == "context_canceled",
                            f"unexpected listen termination ({listener.returncode})")
                count = check_pcm(data, period)
                deadline = time.monotonic() + 3
                while (record / "status").read_text().strip() != "closed" or recorder.exists():
                    check_signal()
                    require(time.monotonic() < deadline, "cancellation left recorder or device open")
                    time.sleep(0.025)
                require(writer.poll() is None, "writer ended before release was observed")
    idle(pcm)
    print(json.dumps({"input": device, "samples": count, "pcmSHA256": hashlib.sha256(data).hexdigest(),
                      "periodSHA256": hashlib.sha256(period).hexdigest()}), flush=True)


def main(mode):
    for sig in (signal.SIGHUP, signal.SIGINT, signal.SIGTERM):
        signal.signal(sig, interrupt)
    name, card, pcm = owned_card()
    idle(pcm, wait=3 if mode == "idle" else 0)
    if mode == "capture":
        cli, agent_pid = managed_target()
        device = input_id(cli, name, card)
        # Two disjoint sets of nonzero sample values reject stale replay on reopen.
        for sign in (1, -1):
            period = struct.pack("<64h", *(sign * n for n in secrets.SystemRandom().sample(range(1, 30000), 64)))
            capture(cli, agent_pid, device, card, pcm, period)
    else:
        require(mode == "idle", "unknown media fixture action")
    check_signal()


if __name__ == "__main__":
    main(sys.argv[1])
