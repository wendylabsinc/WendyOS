"""Observe one real headless Wendy process on its case-private loopback."""

import json
import os
import runpy
import select
import selectors
import signal
import subprocess
import sys
import time
import urllib.error
import urllib.request
from contextlib import ExitStack
from pathlib import Path

base = Path(sys.argv[1])
out = base.parent
model = "qwen2.5:0.5b"
prompts = {
    "service": "Explain in two short sentences why ice floats. Reply in prose without tools.",
    "read": "Use workspace_read on fixture.txt in this project. Reply with the value from that file.",
    "short": "In two short sentences explain why ice floats. Reply in prose without tools.",
    "interactive": "In two short sentences explain why ice floats. Reply in prose without tools.",
    "cancel": "Explain how ice forms in twenty numbered paragraphs. Reply directly without tools.",
}


def save(name, value):
    (out / name).write_text(json.dumps(value, indent=2) + "\n")


def api(route):
    with urllib.request.urlopen("http://127.0.0.1:11434/api/" + route, timeout=2) as response:
        return json.loads(response.read(1 << 20))


def jail(role, *args):
    return [
        "unshare",
        "--mount",
        "--propagation",
        "private",
        "--pid",
        "--fork",
        "--kill-child=KILL",
        "/usr/bin/python3",
        "-I",
        "-B",
        str(base / "jail.py"),
        role,
        Path("/proc/sys/kernel/cap_last_cap").read_text().strip(),
        *args,
    ]


def shutdown(proc, sig):
    if proc.poll() is None:
        proc.send_signal(sig)
        try:
            proc.wait(timeout=8)
        except subprocess.TimeoutExpired:
            proc.kill()
    proc.wait(timeout=5)


def pin_role(launcher, binary, uid):
    """Pin the launched namespace init only after it has execed the expected role binary."""
    deadline = time.monotonic() + 15
    while time.monotonic() < deadline:
        if launcher.poll() is not None:
            raise RuntimeError(f"server launcher exited {launcher.returncode} before admission")
        children = Path(f"/proc/{launcher.pid}/task/{launcher.pid}/children").read_text().split()
        if len(children) > 1:
            raise RuntimeError("unexpected unshare children")
        if children:
            pid = int(children[0])
            fd = os.pidfd_open(pid)
            try:
                if (
                    os.path.samefile(f"/proc/{pid}/exe", binary)
                    and Path(f"/proc/{pid}").stat().st_uid == uid
                ):
                    return pid, fd
            except BaseException:
                os.close(fd)
                raise
            os.close(fd)
        time.sleep(0.025)
    raise TimeoutError("server did not enter its verified role")


def exited(fd, timeout_ms):
    poll = select.poll()
    poll.register(fd, select.POLLIN)
    events = poll.poll(timeout_ms)
    if not events:
        return False
    [(ready, mask)] = events
    if (
        ready != fd
        or not mask & (select.POLLIN | select.POLLHUP)
        or mask & (select.POLLNVAL | select.POLLERR)
    ):
        raise RuntimeError(f"invalid process completion event {events}")
    return True


def stop_server(launcher, fd):
    """First reap the actual server, then its unshare parent, before listener inspection."""
    escalated = False
    try:
        if not exited(fd, 0):
            try:
                signal.pidfd_send_signal(fd, signal.SIGTERM)
            except ProcessLookupError:
                pass
        if not exited(fd, 10000):
            escalated = True
            signal.pidfd_send_signal(fd, signal.SIGKILL)
            if not exited(fd, 5000):
                raise TimeoutError("pinned Ollama PID survived SIGKILL")
        rc = launcher.wait(timeout=5)
        save("server-reaped.json", dict(pidfd_exited=True, launcher_exit=rc, escalated=escalated))
        if escalated:
            raise TimeoutError("Ollama required SIGKILL after TERM deadline")
        if rc != 0:
            raise RuntimeError(f"Ollama launcher exited with status {rc}")
    finally:
        os.close(fd)


def wait_catalog(server):
    deadline = time.monotonic() + 120
    while time.monotonic() < deadline:
        if server.poll() is not None:
            raise RuntimeError("server exited")
        try:
            return api("tags")
        except urllib.error.HTTPError as err:
            # A real response is a terminal admission result. Keep its actual bytes.
            with err:
                body = err.read((1 << 20) + 1)
            (out / "catalog-error.body").write_bytes(body)
            save(
                "catalog-error.json",
                dict(status=err.code, reason=err.reason, headers=list(err.headers.items())),
            )
            raise
        except urllib.error.URLError as err:
            if not isinstance(err.reason, ConnectionRefusedError):
                raise
            time.sleep(0.2)
    raise TimeoutError("catalog readiness deadline")


def turn(kind):
    begin = time.monotonic()
    with (
        (out / (kind + ".stderr")).open("xb", buffering=0) as err,
        (out / (kind + ".stdout")).open("xb", buffering=0) as raw,
        (out / (kind + ".events")).open("x") as times,
    ):
        flags = ["read"] if kind == "read" else []
        proc = subprocess.Popen(
            jail("client", prompts[kind], *flags),
            stdin=subprocess.DEVNULL,
            stdout=subprocess.PIPE,
            stderr=err,
        )
        sent = None
        try:
            pending = b""
            total = 0
            read_started = False
            deadline = begin + 180
            with selectors.DefaultSelector() as selector:
                selector.register(proc.stdout, selectors.EVENT_READ)
                while True:
                    if (
                        not selector.select(max(0, deadline - time.monotonic()))
                        or time.monotonic() > deadline
                    ):
                        raise TimeoutError(kind)
                    chunk = os.read(proc.stdout.fileno(), 65536)
                    if not chunk:
                        break
                    raw.write(chunk)
                    total += len(chunk)
                    if total > 4 << 20:
                        raise ValueError("stdout cap exceeded")
                    pending += chunk
                    while b"\n" in pending:
                        line, pending = pending.split(b"\n", 1)
                        event = json.loads(line)
                        t = time.monotonic()
                        print(t - begin, event["type"], file=times, flush=True)
                        if event["type"] in {"approval", "tool_start", "tool_result"} or event.get(
                            "agent_id"
                        ):
                            if kind != "read" or event.get("agent_id") or event["tool"] != "workspace_read":
                                raise ValueError("unexpected tool or delegation")
                            if event["type"] == "tool_start" and not read_started:
                                assert event["arguments"]["path"] == "fixture.txt"
                                read_started = True
                            elif event["type"] != "tool_result" or not read_started:
                                raise ValueError("unexpected workspace read event")
                        if (
                            kind == "cancel"
                            and sent is None
                            and event["type"] == "text"
                            and event.get("text", "").strip()
                        ):
                            children = (
                                Path(f"/proc/{proc.pid}/task/{proc.pid}/children")
                                .read_text()
                                .split()
                            )
                            assert len(children) == 1
                            pid = int(children[0])
                            fd = os.pidfd_open(pid)
                            try:
                                assert os.path.samefile(
                                    f"/proc/{pid}/exe", base / "client/bin/wendy"
                                )
                                assert Path(f"/proc/{pid}").stat().st_uid == 45192
                                signal.pidfd_send_signal(fd, signal.SIGINT)
                            finally:
                                os.close(fd)
                            sent = time.monotonic()
                            deadline = sent + 10
                            print(sent - begin, "SIGINT", pid, file=times, flush=True)
            rc = proc.wait(timeout=max(0.05, deadline - time.monotonic()))
            save(
                kind + ".exit.json",
                dict(
                    exit=rc,
                    elapsed=time.monotonic() - begin,
                    signal_after=None if sent is None else sent - begin,
                ),
            )
            assert not pending and rc == 0  # ordinary Wendy user cancellation also exits zero
        finally:
            shutdown(proc, signal.SIGTERM)
            # Preserve buffered output even when an unexpected event ended the observation.
            tail = proc.stdout.read((4 << 20) + 1)
            raw.write(tail)
            proc.stdout.close()
            save(kind + ".reap.json", dict(returncode=proc.returncode, trailing_bytes=len(tail)))


def read_wire(kind, timeout):
    result = subprocess.run(
        [
            sys.executable,
            "-IB",
            str(Path(__file__).with_name("workspace_read.py" if kind == "read" else "wire.py")),
            str(out / "loopback.pcap"),
            prompts[kind],
            kind,
        ],
        capture_output=True,
        timeout=timeout,
    )
    if result.returncode:
        raise ValueError(result.stderr.decode(errors="replace"))
    return json.loads(result.stdout)


def run(kind):
    with ExitStack() as stack:
        server_log = stack.enter_context((out / "ollama.log").open("xb", buffering=0))
        trace_log = stack.enter_context((out / "tcpdump.log").open("xb", buffering=0))
        capture = subprocess.Popen(
            [
                "tcpdump",
                "--immediate-mode",
                "-i",
                "lo",
                "-s",
                "0",
                "-U",
                "-nn",
                "-Z",
                "root",
                "-w",
                str(out / "loopback.pcap"),
                "tcp port 11434",
            ],
            stderr=trace_log,
            stdin=subprocess.DEVNULL,
        )
        stack.callback(shutdown, capture, signal.SIGINT)
        end = time.monotonic() + 5
        while b"listening on lo" not in (out / "tcpdump.log").read_bytes():
            if capture.poll() is not None or time.monotonic() >= end:
                raise RuntimeError("tcpdump failed readiness")
            time.sleep(0.05)
        server = subprocess.Popen(
            jail("server"), stdout=server_log, stderr=server_log, stdin=subprocess.DEVNULL
        )
        stack.callback(shutdown, server, signal.SIGTERM)
        pid, descriptor = pin_role(server, base / "server/bin/ollama", 45191)
        stack.callback(stop_server, server, descriptor)
        tags = wait_catalog(server)
        save("tags.json", tags)
        (item,) = tags["models"]
        assert (
            item["name"] == model
            and item["digest"] == "a8b0c51577010a279d933d14c2a8ab4b268079d44c5c8830c0a93900f1827c67"
        )
        version = api("version")
        save("version.json", version)
        assert version["version"] == "0.40.13"
        if kind == "service":
            service = runpy.run_path(str(Path(__file__).with_name("agent_service.py")))
            answer = service["run"](
                base, jail("client", "agent"), prompts[kind], pin_role, shutdown
            )
        elif kind == "interactive":
            terminal = runpy.run_path(str(Path(__file__).with_name("interactive.py")))
            terminal["run"](jail("client"), prompts[kind], Path(sys.argv[3]).parent, out, shutdown)
        else:
            turn(kind)
        (loaded,) = api("ps")["models"]
        save("loaded.json", loaded)
        assert loaded["size_vram"] == 0 and loaded["context_length"] == 32768
        assert loaded["name"] == model and loaded["digest"] == item["digest"]
        assert b"truncating input prompt" not in (out / "ollama.log").read_bytes().lower()
        # Wait only for delivery of already-generated packets.
        if kind in {"short", "cancel"}:
            events = [
                json.loads(row) for row in (out / (kind + ".stdout")).read_bytes().splitlines()
            ]
            received = "".join(e["text"] for e in events if e["type"] == "text")
            (cli_usage,) = [e["usage"] for e in events if e["type"] == "usage"]
            assert received.strip()
        deadline = time.monotonic() + 5
        while True:
            if capture.poll() is not None:
                raise RuntimeError("tcpdump exited before drain")
            try:
                candidate = read_wire(kind, max(0.001, deadline - time.monotonic()))
                if kind == "read":
                    # The verifier joins both exchanges to the complete CLI event stream.
                    save("drain.json", candidate)
                    break
                delivered = "".join(candidate["chunks"])
                if kind == "service":
                    matched = delivered == answer
                elif kind == "interactive":
                    terminal["verify_answer"](
                        json.loads((out / "terminal.json").read_bytes()), candidate
                    )
                    matched = True
                elif kind == "cancel":
                    matched = delivered.startswith(received)
                else:
                    counts = candidate["usage"]
                    matched = (
                        delivered == received
                        and counts["prompt_tokens"] == cli_usage["input_tokens"]
                        and counts["completion_tokens"] == cli_usage["output_tokens"]
                    )
                if not matched:
                    raise ValueError("wire delivery does not match the received CLI events")
                save("drain.json", candidate)
                break
            except ValueError:
                if time.monotonic() >= deadline:
                    raise
                time.sleep(0.05)
    assert "0 packets dropped by kernel" in (out / "tcpdump.log").read_text()
    save("wire.json", read_wire(kind, 5))


if __name__ == "__main__":
    run(sys.argv[2])
