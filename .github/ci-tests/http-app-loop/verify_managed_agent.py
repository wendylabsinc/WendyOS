"""Verify the wrapper's Linux Agent and private container runtime before app operations."""
import os
from pathlib import Path
import socket
import struct
import sys


def require(condition, message):
    if not condition:
        raise SystemExit("Managed HTTP fixture: " + message)


def parent(process):
    # comm is parenthesized and can contain spaces.
    return int((process / "stat").read_text().rsplit(")", 1)[1].split()[1])


def verify_agent_identity(run, bin_dir):
    managed = run.resolve(strict=True) / "managed-agent"
    pid = int((managed / "pid").read_text())
    agent = Path("/proc") / str(pid)
    require((agent / "exe").samefile(bin_dir / "wendy-agent"), "unexpected Agent executable")
    env = (agent / "environ").read_bytes().split(b"\0")
    require(os.fsencode("WENDY_CONFIG_PATH=" + str(managed / "config")) in env,
            "Agent does not own this run's config")
    require(b"WENDY_AGENT_PORT=50051" in env, "wrong managed port")
    launcher = parent(agent)
    ancestor = os.getpid()
    while ancestor > 1 and ancestor != launcher:
        ancestor = parent(Path("/proc") / str(ancestor))
    require(ancestor == launcher and launcher > 1, "Agent and scenario do not share a launcher")
    args = (Path("/proc") / str(launcher) / "cmdline").read_bytes().split(b"\0")
    require(any(Path(os.fsdecode(a)).name == "E2ETest.sh" for a in args), "unexpected launcher")

    # The same PID must own every listener for this port, including IPv6 dual-stack.
    listeners = set()
    for name in ("tcp", "tcp6"):
        table = Path("/proc/net") / name
        if table.exists():
            for row in table.read_text().splitlines()[1:]:
                fields = row.split()
                if fields[3] == "0A" and int(fields[1].split(":")[1], 16) == 50051:
                    listeners.add("socket:[" + fields[9] + "]")
    owned = set()
    for fd in (agent / "fd").iterdir():
        try:
            owned.add(os.readlink(fd))
        except FileNotFoundError:
            continue
    require(bool(listeners) and listeners <= owned, "loopback listener ownership mismatch")

    require(Path("/proc/self/ns/mnt").samefile(agent / "ns/mnt"), "unexpected Agent namespace")
    return managed, pid, owned


def verify_target(run, bin_dir):
    _, pid, owned = verify_agent_identity(run, bin_dir)
    return pid, owned


def verify_identity(run, bin_dir):
    managed, pid, owned = verify_agent_identity(run, bin_dir)
    return managed, owned, pid


def verify(run, bin_dir):
    managed, pid, owned = verify_agent_identity(run, bin_dir)
    verify_log_store(managed / "config/state/telemetry", owned, pid)


def verify_log_store(store, owned, pid):
    # A previously written file alone cannot prove this Agent has a disk writer.
    for segment in store.glob("logs-*.bin"):
        if str(segment) in owned and segment.is_file() and segment.stat().st_size > 0:
            print(f"Managed Agent {pid} has written {segment.name} in its private telemetry store")
            return
    raise SystemExit("Managed HTTP fixture: Agent has no open, nonempty private log segment")


def verify_runtime():
    require(sys.platform == "linux", "requires Linux")
    # A separate mount namespace alone may still expose the host's socket and data.
    namespace = Path("/proc/self/ns/mnt")
    require(not namespace.samefile("/proc/1/ns/mnt"), "requires a private mount namespace")
    for path in ("run", "var", "etc"):
        require(not Path("/" + path).samefile("/proc/1/root/" + path), "shared /" + path)
    with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as client:
        client.connect("/run/containerd/containerd.sock")
        peer, _, _ = struct.unpack("3i", client.getsockopt(socket.SOL_SOCKET, socket.SO_PEERCRED, 12))
    require(namespace.samefile(Path("/proc") / str(peer) / "ns/mnt"),
            "containerd belongs to a different mount namespace")
    return peer


if __name__ == "__main__":
    if len(sys.argv) == 4 and sys.argv[1] == "--simulator-agent":
        run = Path(sys.argv[2])
        _, pid, _ = verify_agent_identity(run, run / "coverage/bin")
        require(str(pid) == sys.argv[3], "wrong wrapper Agent PID")
        print(f"Verified simulator wrapper Agent {pid} at 127.0.0.1:50051")
        sys.exit(0)
    verify_runtime()
    if sys.argv[1:] == ["--preflight"]:
        # Catch an occupied Agent port before starting the wrapper's Agent.
        with socket.socket() as probe:
            probe.bind(("127.0.0.1", 50051))
    else:
        verify(Path(sys.argv[1]), Path(sys.argv[2]))
