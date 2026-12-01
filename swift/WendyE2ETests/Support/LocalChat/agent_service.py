"""One real operator task, retried against the same state on two service processes."""

import json
import os
import re
import secrets
import signal
import socket
import subprocess
import time
import uuid
from contextlib import ExitStack, contextmanager


def run(base, command, prompt, pin_role, shutdown):
    out = base.parent
    env = {**os.environ, "WENDY_AGENT_TOKEN": secrets.token_hex(32)}
    request = str(uuid.uuid4())
    name = "operator-" + request
    state = "/home/chat/task-state"
    assert not os.path.lexists(base / "client" / state.lstrip("/"))
    config = base / "client/etc/agent.json"
    with config.open("x") as f:
        json.dump(
            {
                "name": name,
                "profile": "fleet",
                "workspace": "/project",
                "model": {
                    "provider": "ollama",
                    "model": "qwen2.5:0.5b",
                    "base_url": "http://127.0.0.1:11434/v1",
                    "max_tokens": 256,
                },
                "allow_tools": [],
                "no_memory": True,
                "task_timeout_seconds": 180,
            },
            f,
        )
    config.chmod(0o444)
    (out / "agent-config.json").write_bytes(config.read_bytes())
    (out / "request-id").write_text(request + "\n")

    @contextmanager
    def serving(label, port):
        log = out / (label + ".log")
        with ExitStack() as stack:
            output = stack.enter_context(log.open("xb"))
            args = [
                "serve",
                "--config",
                "/etc/agent.json",
                "--state-dir",
                state,
                "--listen",
                f"127.0.0.1:{port}",
            ]
            (out / (label + ".argv.json")).write_text(json.dumps(["wendy", "agent", *args]))
            proc = subprocess.Popen(
                [*command, *args],
                stdin=subprocess.DEVNULL,
                stdout=output,
                stderr=output,
                env=env,
            )
            stack.callback(shutdown, proc, signal.SIGTERM)
            pid, fd = pin_role(proc, base / "client/bin/wendy", 45192)
            stack.callback(os.close, fd)
            deadline = time.monotonic() + 10
            pattern = rf"^Agent {name} listening at http://127\.0\.0\.1:(\d+); state: {state}$"
            while not (ready := re.search(pattern, log.read_text(), re.MULTILINE)):
                if proc.poll() is not None or time.monotonic() >= deadline:
                    raise RuntimeError(f"{label} failed to listen: {log.read_text()}")
                time.sleep(0.05)
            actual = int(ready[1])
            assert 0 < actual <= 65535 and port in (0, actual)
            try:
                yield actual
            finally:
                # Close the pinned service normally on command failure too.
                signal.pidfd_send_signal(fd, signal.SIGTERM)
                status = proc.wait(timeout=12)
                (out / (label + ".exit")).write_text(f"{status}\n")
                assert status == 0, (label, status)
                try:
                    with socket.create_connection(("127.0.0.1", actual), timeout=1):
                        raise RuntimeError(f"{label} still accepts connections after exit")
                except ConnectionRefusedError:
                    pass
                (out / (label + ".stopped.json")).write_text(
                    json.dumps({"pid": pid, "port": actual})
                )

    def cli(label, port, args, *, conflict=False, timeout=15):
        stdout = out / (label + ".stdout")
        stderr = out / (label + ".stderr")
        args = [*args, "--url", f"http://127.0.0.1:{port}"]
        (out / (label + ".argv.json")).write_text(json.dumps(["wendy", "agent", *args]))
        with stdout.open("xb") as raw, stderr.open("xb") as err:
            result = subprocess.run(
                [*command, *args],
                stdin=subprocess.DEVNULL,
                stdout=raw,
                stderr=err,
                env=env,
                timeout=timeout,
                check=False,
            )
        (out / (label + ".exit")).write_text(f"{result.returncode}\n")
        if conflict:
            assert result.returncode == 1 and not stdout.read_bytes(), (label, result.returncode)
            assert "agent returned HTTP 409" in stderr.read_text(), stderr.read_text()
        else:
            result.check_returncode()
            return json.loads(stdout.read_bytes())

    submission = ["send", "--wait", "--request-id", request, "--prompt"]
    send = [*submission, prompt]
    with serving("first-service", 0) as port:
        cli("empty", port, ["tasks"])
        first = cli("submitted", port, send, timeout=200)
        task_id = str(uuid.UUID(first["id"]))
        cli("replayed", port, send)
        cli("conflict", port, [*submission, prompt + " Give a longer explanation."], conflict=True)
        cli("retained", port, ["tasks"])
    with serving("restarted-service", port) as restored:
        cli("retrieved", restored, ["get", "--task", task_id])
        cli("restored-replay", restored, send)
        cli("restored-list", restored, ["tasks"])
    return first["artifacts"][0]["parts"][0]["text"]
