"""Containerd/HTTP observations still used by build recovery and Agent lifecycle fixtures."""
from pathlib import Path
import subprocess
import uuid

from compose_pair import read_service, task_ids

CTR = ["ctr", "--address", "/run/containerd/containerd.sock", "-n", "default"]


def require(condition, message):
    if not condition:
        raise ValueError(message)

def output(*args):
    return subprocess.check_output(args, text=True, timeout=10)


def start_ticks(pid):
    return int(Path(f"/proc/{pid}/stat").read_text().rsplit(")", 1)[1].split()[19])


def task_service(app, role, port, pid):
    born = start_ticks(pid)
    http = read_service(app, port)
    listeners = output("ss", "-Hltnp", f"sport = :{port}").splitlines()
    require(len(listeners) == 1 and f"pid={pid}," in listeners[0], f"wrong listener for {app}_{role}: {listeners}")
    require(uuid.UUID(http["instance"]).int != 0 and http["requests"] > 0, f"invalid HTTP instance: {http}")
    return {"pid": pid, "startTicks": born, "instance": http["instance"], "version": http["version"]}

def sentinel(app, port):
    pid = task_ids(app, ("web",))["web"]
    record = task_service(app, "web", port, pid)
    require(record["version"] == "1.0.0" and task_ids(app, ("web",))["web"] == pid
            and start_ticks(pid) == record["startTicks"],
            f"wrong sentinel version or process: {record}")
    return record
