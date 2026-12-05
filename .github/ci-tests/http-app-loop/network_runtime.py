"""Read-only observations of the private Ubuntu app-network runtime."""
import json
import os
from pathlib import Path
import runpy
import socket
import subprocess
import sys

CTR = ("ctr", "--address", "/run/containerd/containerd.sock", "--namespace", "default")
managed = runpy.run_path(str(Path(__file__).with_name("verify_managed_agent.py")))


def require(ok, message):
    if not ok:
        raise RuntimeError(message)


def output(*args):
    return subprocess.check_output(args, text=True, timeout=10).strip()


def ns(pid, kind):
    return Path(f"/proc/{pid}/ns/{kind}").stat().st_ino


def runtime(agent=None):
    if sys.platform != "linux":
        sys.exit("App network fixture requires Linux")
    # The private PID 1 retains the guest's procfs and network view. The test
    # launcher remounts procfs for its inner mount, PID and network view.
    for kind in ("mnt", "pid", "net"):
        guest = Path(f"/proc/1/root/proc/1/ns/{kind}").stat().st_ino
        require(ns("self", kind) != guest, f"shared guest {kind} namespace")
    daemon = managed["verify_runtime"]()
    require(Path(f"/proc/{daemon}/comm").read_text().strip() == "containerd", "unexpected socket peer")
    for pid in (daemon, agent) if agent else (daemon,):
        for kind in ("mnt", "pid", "net"):
            require(ns(pid, kind) == ns("self", kind), f"{pid} outside runtime {kind} namespace")
    if agent is None:
        links = json.loads(output("ip", "-j", "link"))
        require(len(links) == 1 and links[0]["ifname"] == "lo" and "UP" in links[0]["flags"],
                "runtime must start with owned loopback only")
    require(output("findmnt", "-n", "-o", "PROPAGATION", "-T", "/") == "private", "shared mount propagation")
    return dict(containerd=identity(daemon), agent=identity(agent) if agent else None, probe=identity(os.getpid()),
                namespaces={kind: ns("self", kind) for kind in ("mnt", "pid", "net")})


def inventory():
    rows = output(*CTR, "tasks", "ls").splitlines()
    require(rows and rows[0].split() == ["TASK", "PID", "STATUS"], "unknown task inventory")
    return ({name: (int(pid), status) for name, pid, status in (row.split() for row in rows[1:])},
            set(output(*CTR, "containers", "ls", "-q").splitlines()))


def identity(pid):
    return [pid, int(Path(f"/proc/{pid}/stat").read_text().rsplit(")", 1)[1].split()[19])]


def main(phase, *args):
    if phase == "before":
        run_dir, bin_dir, image = args
        _, _, agent = managed["verify_identity"](Path(run_dir), Path(bin_dir))
        print(json.dumps(runtime(agent)))
        require(inventory() == ({}, set()), "requires an empty private containerd inventory")
        for port in (18080, 8080):
            with socket.socket() as probe:
                probe.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
                probe.bind(("0.0.0.0", port))
        images = [row.split() for row in output(*CTR, "images", "ls").splitlines()[1:]]
        require(any(row[0] == image and row[2] == image.split("@")[1] for row in images),
                "pinned image must already be loaded into the private runtime")
    else:
        raise ValueError(phase)


if __name__ == "__main__":
    main(*sys.argv[1:])
