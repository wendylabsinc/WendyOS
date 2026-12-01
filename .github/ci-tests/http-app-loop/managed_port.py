"""Select a managed guest HTTP port outside its TCP auto-allocation range."""
import errno
from pathlib import Path
import random
import socket
import sys

IPV4_SETTINGS = Path("/proc/sys/net/ipv4")


def numbers(path, count):
    fields = path.read_text(encoding="ascii").split()
    if len(fields) != count or not all(value.isdecimal() for value in fields):
        raise ValueError(f"invalid {path.name}: {fields}")
    return [int(value) for value in fields]


def probe(port):
    # Hold separate wildcard sockets simultaneously; v6-only keeps the IPv6
    # check independent from IPv4. Neither socket permits address reuse.
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as v4:
        v4.bind(("0.0.0.0", port))
        v4.listen()
        try:
            v6 = socket.socket(socket.AF_INET6, socket.SOCK_STREAM)
        except OSError as exc:
            if exc.errno == errno.EAFNOSUPPORT:
                return  # This kernel has no IPv6 sockets.
            raise
        with v6:
            v6.setsockopt(socket.IPPROTO_IPV6, socket.IPV6_V6ONLY, 1)
            v6.bind(("::", port))
            v6.listen()


def select_port(settings, excluded):
    low, high = numbers(settings / "ip_local_port_range", 2)
    floor, = numbers(settings / "ip_unprivileged_port_start", 1)
    if not (1 <= low <= high <= 65535 and 0 <= floor <= 65535):
        raise ValueError(f"invalid guest TCP settings: ephemeral={low}-{high}, unprivileged={floor}")
    candidates = [p for p in range(max(1024, floor), 65536) if not low <= p <= high and p not in excluded]
    # This bounded search ends before the manifest is written or deployment begins.
    attempts = min(32, len(candidates))
    for port in random.sample(candidates, attempts):
        try:
            probe(port)
        except OSError as exc:
            if exc.errno == errno.EADDRINUSE:
                continue
            raise
        print(f"managed HTTP port={port} ephemeral={low}-{high} firstUnprivileged={floor}", file=sys.stderr)
        return port
    raise RuntimeError(f"no free managed HTTP port in {attempts} probes outside {low}-{high} (floor {floor})")


if __name__ == "__main__":
    print(select_port(IPV4_SETTINGS, {int(arg) for arg in sys.argv[1:]}))
