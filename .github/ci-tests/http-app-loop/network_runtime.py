"""Read-only observations of the private Ubuntu app-network runtime."""
import hashlib
import ipaddress
import json
import os
from pathlib import Path
import runpy
import socket
import subprocess
import sys
import time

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


def task(app, service=""):
    name = app + "_" + service if service else app
    tasks, _ = inventory()
    pid, status = tasks[name]
    info = json.loads(output(*CTR, "containers", "info", name))
    labels = info["Labels"]
    require(status == "RUNNING" and pid > 1 and labels["sh.wendy/app.id"] == app and
            labels.get("sh.wendy/service", "") == service, f"incorrect task owner: {name}")
    caps = next(line.split()[1] for line in Path(f"/proc/{pid}/status").read_text().splitlines()
                if line.startswith("CapEff:"))
    require(int(caps, 16) & (1 << 12) == 0, f"unexpected CAP_NET_ADMIN: {name}")
    if service:
        require(labels["sh.wendy/isolation"] == "isolated", f"incorrect isolation: {name}")
    shim = int(Path(f"/proc/{pid}/stat").read_text().rsplit(")", 1)[1].split()[1])
    require(Path(f"/proc/{shim}/exe").resolve().name == "containerd-shim-runc-v2" and
            ns(shim, "net") == ns("self", "net") and ns(shim, "pid") == ns("self", "pid"),
            f"unexpected shim for {name}")
    row = dict(process=identity(pid), shim=identity(shim), netns=ns(pid, "net"))
    Path(name + ".task.json").write_text(json.dumps(row))
    return row


def require_no_default(ip):
    for family in ("-4", "-6"):
        routes = json.loads(output(*ip, family, "route", "show", "table", "all"))
        require(not any(r.get("dst") in ("default", "0.0.0.0/0", "::/0") and
                        r.get("type", "unicast") == "unicast" for r in routes),
                f"unexpected {family} default route: {routes}")


def wait_for_offline_listener(row):
    pid, ticks = row["process"]
    proc = Path(f"/proc/{pid}")
    deadline = time.monotonic() + 5
    while time.monotonic() < deadline:
        require(identity(pid) == [pid, ticks] and ns(pid, "net") == row["netns"],
                f"offline task identity changed: {row}")
        # /proc/PID/net/tcp includes every socket in the task's namespace.
        # Match the wildcard listener to a descriptor held by this task itself.
        listeners = {}
        for line in (proc / "net/tcp").read_text().splitlines()[1:]:
            fields = line.split()
            if fields[1] == "00000000:1F90" and fields[3] == "0A":
                inode = int(fields[9])
                listeners[f"socket:[{inode}]"] = inode
        if listeners:
            for fd in (proc / "fd").iterdir():
                try:
                    target = os.readlink(fd)
                except FileNotFoundError:
                    continue
                if target in listeners:
                    require(identity(pid) == [pid, ticks] and ns(pid, "net") == row["netns"],
                            f"offline task changed during listener observation: {row}")
                    return dict(address="0.0.0.0", port=8080, inode=listeners[target], fd=int(fd.name))
        time.sleep(0.05)
    raise RuntimeError(f"offline task {pid}/{ticks} in netns {row['netns']} did not own a listener on 8080")


def service_network(app, service, *, bridge_internet=False):
    row = task(app, service)
    pid = row["process"][0]
    ip = ("nsenter", "-t", str(pid), "-n", "ip", "-j")
    iface, = json.loads(output(*ip, "-4", "address", "show", "dev", "eth0"))
    addr, = iface["addr_info"]
    if not bridge_internet:
        require_no_default(ip)
    address = ipaddress.IPv4Interface(f"{addr['local']}/{addr['prefixlen']}")
    name = f"{app}_{service}"
    lease = CNI / app / ("wendy-" + app) / str(address.ip)
    require(lease.read_text().splitlines() == [name, "eth0"], f"wrong IPAM owner for {address}")
    iflink = int(Path(f"/proc/{pid}/root/sys/class/net/eth0/iflink").read_text())
    peer, = [link for link in json.loads(output("ip", "-j", "link")) if link["ifindex"] == iflink]
    bridge, = json.loads(output("ip", "-j", "-4", "addr", "show", "dev", peer["master"]))
    gateway, = [x["local"] for x in bridge["addr_info"] if ipaddress.IPv4Address(x["local"]) in address.network]
    if bridge_internet:
        default, = json.loads(output(*ip, "-4", "route", "show", "default"))
        require((default.get("gateway"), default.get("dev")) == (gateway, "eth0"),
                f"bridge default route does not use its owned gateway: {default}")
    row.update(ip=str(address.ip), subnet=str(address.network), gateway=gateway, veth=peer["ifname"],
               ifindex=peer["ifindex"], bridge=peer["master"])
    require(row["netns"] != ns("self", "net") and address.network.prefixlen == 28
            and address.ip in ipaddress.IPv4Network("10.0.0.0/8"),
            f"unexpected namespace or subnet: {row}")
    return row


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
    if phase == "preflight":
        print(json.dumps(runtime()))
        return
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
    elif phase == "host":
        row = task(*args)
        require(row["netns"] == ns("self", "net"), "host peer has a private namespace")
        print(json.dumps(row))
    elif phase == "offline":
        row = task(*args)
        pid = str(row["process"][0])
        require(row["netns"] != ns("self", "net"), "offline task shares runtime network")
        ip = ("nsenter", "-t", pid, "-n", "ip", "-j")
        require([x["ifname"] for x in json.loads(output(*ip, "link"))] == ["lo"], "offline interfaces")
        require_no_default(ip)
        row["listener"] = wait_for_offline_listener(row)
        tasks, _ = inventory()
        require(tasks.get(args[0]) == (row["process"][0], "RUNNING"), "offline task replaced before attach")
        print(json.dumps(row))
    elif phase == "services":
        app, = args
        rows = {s: service_network(app, s) for s in ("api", "worker")}
        require(not output("ss", "-H", "-lnt", "sport = :8080"), "published host listener on API port")
        a, w = rows.values()
        require(all(a[k] != w[k] for k in ("process", "netns", "ip", "ifindex")) and
                all(a[k] == w[k] for k in ("subnet", "bridge")), f"incorrect service isolation: {rows}")
        require(a["bridge"] == "wendy-" + hashlib.sha256(app.encode()).hexdigest()[:8], "wrong app bridge")
        hosts_path = Path(f"/proc/{w['process'][0]}/root/etc/hosts")
        try:
            hosts = hosts_path.read_text().splitlines()
        except FileNotFoundError:
            hosts = []  # Record the missing alias and still attempt the real HTTP request.
        aliases = [line.partition("#")[0].split() for line in hosts]
        w["apiAliases"] = [entry[0] for entry in aliases if "api" in entry[1:]]
        Path(app, "network.json").write_text(json.dumps(rows))
        print(json.dumps(rows))
    elif phase in ("stopped", "removed"):
        retired(args[0], phase == "removed")
    elif phase == "empty":
        require(inventory() == ({}, set()), "residual tasks or containers")
        for receipt in Path.cwd().glob("*.task.json"):
            row = json.loads(receipt.read_text())
            for key in ("process", "shim"):
                pid, ticks = row[key]
                for _ in range(20):
                    try:
                        if identity(pid) != [pid, ticks]:
                            break
                    except FileNotFoundError:
                        break
                    time.sleep(0.1)
                else:
                    raise RuntimeError(f"{receipt}: {key} {pid} survived removal")
        for port in (18080, 8080):
            require(not output("ss", "-H", "-lnt", f"sport = :{port}"), f"residual listener on {port}")
    else:
        raise ValueError(phase)


if __name__ == "__main__":
    main(*sys.argv[1:])
