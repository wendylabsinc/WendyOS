"""Read-only observations of the private Ubuntu app-network runtime."""
import hashlib
import json
import os
from pathlib import Path
import runpy
import socket
import subprocess
import sys

CTR = ("ctr", "--address", "/run/containerd/containerd.sock", "--namespace", "default")
CNI = Path("/run/wendy/cni")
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


def retired(app, removed, services=("api", "worker")):
    tasks, containers = inventory()
    state = Path(app, "network.json")
    rows = json.loads(state.read_text()) if state.exists() else {}
    nat = output("iptables", "-t", "nat", "-S")
    rules = output("iptables", "-t", "filter", "-S")
    reply_rules = json.loads(output("ip", "-j", "-4", "rule", "show"))
    links = json.loads(output("ip", "-j", "link"))
    namespaces = {int(n) for n in output("lsns", "-rn", "-t", "net", "-o", "NS").splitlines()}
    require(ns("self", "net") in namespaces, "incomplete namespace inventory")
    for service in services:
        name = app + "_" + service
        require(name not in tasks, "residual task: " + name)
        require((name in containers) != removed, "unexpected container inventory: " + name)
        require(not os.path.lexists("/run/wendy/netns/" + name), "residual namespace mount: " + name)
        owner = f"wendy-{app}/{name}/eth0"
        digest = hashlib.sha256(owner.encode()).hexdigest()
        chain = "CNI-" + hashlib.sha512(("wendy-" + app + name).encode()).hexdigest()[:24]
        require(chain not in nat and name not in nat and digest not in rules and
                not (CNI / "bridge-internet" / (digest + ".json")).exists(), "residual rules: " + name)
        if service in rows:
            row = rows[service]
            require(row["netns"] not in namespaces, "residual app namespace: " + name)
            require(not any(rule.get("priority") == 18863 and rule.get("dst") in
                            (row["ip"], row["ip"] + "/32") for rule in reply_rules), "residual app reply rule")
            require(all(link["ifindex"] != row["ifindex"] for link in links), "residual veth: " + name)
            pid = row["process"][0]
            require(not Path(f"/proc/{pid}").exists() or identity(pid) != row["process"], "process survived")
    # The network directory also contains a lock and the allocator's cursor.
    leases = CNI / app / ("wendy-" + app)
    if leases.exists():
        require(all(p.name == "lock" or p.name.startswith("last_reserved_ip.") for p in leases.iterdir()),
                f"unreleased IPAM lease in {leases}")
    bridge = "wendy-" + hashlib.sha256(app.encode()).hexdigest()[:8]
    require(not any(link.get("master") == bridge for link in links), "bridge still has an attached interface")
    bridges = {bridge}
    registry = CNI / "subnets.json"
    print(json.dumps(dict(retainedBridges=[x["ifname"] for x in links if x["ifname"] in bridges],
                          retainedSubnet=json.loads(registry.read_text()).get(app) if registry.exists() else None)))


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
    elif phase in ("stopped", "removed"):
        retired(args[0], phase == "removed")
    else:
        raise ValueError(phase)


if __name__ == "__main__":
    main(*sys.argv[1:])
