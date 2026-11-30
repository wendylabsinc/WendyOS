"""Scenario-owned observer for the disabled Cloud tunnel app contract.

Functional evidence only: an HTTP reply cannot prove endpoint mTLS. Do not run
against Cloud until the CLI app-port route satisfies AAA v0.27 section 5.8.
"""
import argparse
import http.client
import json
import os
from pathlib import Path
import shutil
import signal
import socket
import subprocess
import sys
import time
import uuid


def require_reply(reply, *, app, instance, nonce, minimum_requests):
    assert set(reply) == {"app", "instance", "version", "requests", "nonce", "source"}
    assert reply["app"] == app, "reply belongs to another app"
    assert reply["instance"] == instance, "reply belongs to another process"
    assert reply["version"] == "1.0.0", "wrong fixture version"
    assert reply["nonce"] == nonce, "stale or unrelated challenge reply"
    assert reply["source"] == "http-app-loop/challenge-v1", "wrong fixture protocol"
    assert type(reply["requests"]) is int and reply["requests"] > minimum_requests


def owned_listener(pid, port):
    """Require this exact child to own the exact IPv4 loopback TCP listener."""
    if sys.platform == "linux":
        inodes = set()
        for line in Path("/proc/net/tcp").read_text().splitlines()[1:]:
            row = line.split()
            if row[1] == f"0100007F:{port:04X}" and row[3] == "0A":
                inodes.add(row[9])
        child = set()
        for entry in Path(f"/proc/{pid}/fd").iterdir():
            try:
                child.add(os.readlink(entry))
            except FileNotFoundError:
                pass
        return len(inodes) == 1 and {f"socket:[{inode}]" for inode in inodes} <= child
    assert sys.platform == "darwin", "listener ownership requires Linux procfs or macOS lsof"
    result = subprocess.run(
        ["/usr/sbin/lsof", "-a", "-p", str(pid), "-nP", f"-iTCP:{port}", "-sTCP:LISTEN", "-Fn"],
        capture_output=True, text=True, check=False,
    )
    return result.returncode == 0 and result.stdout.splitlines().count(f"n127.0.0.1:{port}") == 1


def require_closed(port):
    with socket.socket() as probe:
        probe.settimeout(1)
        assert probe.connect_ex(("127.0.0.1", port)) != 0, "local listener survived CLI exit"
    with socket.socket() as probe:
        probe.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        probe.bind(("127.0.0.1", port))
        probe.listen()
        with socket.create_connection(probe.getsockname(), timeout=1):
            accepted, _ = probe.accept()
            accepted.close()
    print("Exact local endpoint closed; bind/listen/connect positive control passed")


def forward(args):
    assert args.endpoint == "api.dev.wendy.sh:443"
    assert args.tenant == "45daaa8d-c04a-44b7-929e-b70aa6c124b9"
    assert args.asset == "b704d85a-fbf9-4ed2-ac9a-484c8d74de8b"
    assert str(uuid.UUID(args.instance)) == args.instance
    assert args.app.startswith("e2e-") and str(uuid.UUID(args.app[4:])) == args.app[4:]
    assert 1 <= args.remote_port <= 65535
    for key in ("WENDY_AGENT_SOCKET", "WENDY_CLOUD_INSECURE", "WENDY_BROKER_URL"):
        assert not os.environ.get(key), f"unset ambient {key} before the contract"
    # Reserve only to select an unused port; subsequent ownership verification
    # fails closed if another process wins the unavoidable public-CLI bind race.
    with socket.socket() as reservation:
        reservation.bind(("127.0.0.1", 0))
        port = reservation.getsockname()[1]
    command = [shutil.which("wendy"), "cloud", "tunnel", f"{port}:{args.remote_port}",
               "--cloud-grpc", args.endpoint, "--device", args.asset, "--json"]
    assert command[0], "current runner-built CLI is required"
    print("CLI:", " ".join(command), flush=True)
    child = subprocess.Popen(command, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
                             stderr=subprocess.PIPE, start_new_session=True)
    primary = None
    try:
        deadline = time.monotonic() + 45
        while not owned_listener(child.pid, port):
            assert child.poll() is None, "CLI exited before owning its listener"
            assert time.monotonic() < deadline, "CLI listener startup exceeded 45 seconds"
            time.sleep(0.1)
        minimum = args.minimum_requests
        for _ in range(2):
            nonce = str(uuid.uuid4())  # Generated only after the child owns the listener.
            connection = http.client.HTTPConnection("127.0.0.1", port, timeout=30)
            try:
                connection.request("GET", "/challenge/" + nonce, headers={"Cache-Control": "no-store"})
                response = connection.getresponse()
                assert response.status == 200, "forwarded challenge failed"
                raw = response.read(4097)
                assert len(raw) <= 4096, "oversized fixture response"
                reply = json.loads(raw)
                require_reply(reply, app=args.app, instance=args.instance, nonce=nonce,
                              minimum_requests=minimum)
                minimum = reply["requests"]
            finally:
                connection.close()
        assert owned_listener(child.pid, port), "listener changed ownership while forwarding"
    except BaseException as error:
        primary = error
    finally:
        try:
            if child.poll() is None:
                try:
                    os.killpg(child.pid, signal.SIGINT)
                except ProcessLookupError:
                    pass  # The owned child exited between poll and signal.
            stdout, stderr = child.communicate(timeout=15)
        except subprocess.TimeoutExpired:
            os.killpg(child.pid, signal.SIGKILL)
            child.communicate(timeout=5)
            primary = primary or AssertionError("CLI did not stop within 15 seconds")
        finally:
            require_closed(port)
    if primary is not None:
        raise primary
    assert child.returncode == 0, "CLI cancellation did not exit successfully"
    notice = f"127.0.0.1:{port}"
    output = (stdout + stderr).decode(errors="replace")
    assert "Forwarding " in output and notice in output and "(via cloud)" in output
    assert "Cloud tunnel failed:" not in output, "CLI reported a forwarding failure"
    # Do not export arbitrary captured CLI output or configuration/credentials.
    print(f"Two fresh replies: app={args.app} instance={args.instance} source=http-app-loop/challenge-v1")
    print(f"Selected Dev tenant={args.tenant} asset={args.asset}; CLI cancellation exit=0")


if __name__ == "__main__":
    def cancelled(_signal, _frame):
        raise SystemExit("scenario observer cancelled; reconciling owned CLI")

    signal.signal(signal.SIGTERM, cancelled)
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("endpoint", "tenant", "asset", "app", "instance"):
        parser.add_argument("--" + name, required=True)
    parser.add_argument("--remote-port", type=int, required=True)
    parser.add_argument("--minimum-requests", type=int, required=True)
    forward(parser.parse_args())
