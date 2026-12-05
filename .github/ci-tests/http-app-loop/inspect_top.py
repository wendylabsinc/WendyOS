"""Inspect the private containerd tasks used by the app fixture."""
import subprocess


def require(ok, message):
    if not ok:
        raise ValueError(message)


def ctr(*args):
    return subprocess.check_output(
        ["ctr", "--address", "/run/containerd/containerd.sock", "-n", "default", *args],
        text=True, timeout=5,
    ).splitlines()
