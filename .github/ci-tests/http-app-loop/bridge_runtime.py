"""Prepare the bridge app project and record its network and HTTP observations."""
import errno
import hashlib
import json
import os
from pathlib import Path
import runpy
import shlex
import socket
import struct
import sys
import uuid

net = runpy.run_path(str(Path(__file__).with_name("network_runtime.py")))
require, output = net["require"], net["output"]
PEER_DIR = Path("/run/wendy-e2e-egress")
PEER_ADDRESS = "192.0.2.2"
RUNTIME_ADDRESS = "192.0.2.1"


def endpoint():
    pid = int((PEER_DIR / "pid").read_text())
    proc = Path("/proc") / str(pid)
    own_ns = net["ns"]
    server = str(Path(__file__).with_name("bridge_http.py").resolve())
    argv = (proc / "cmdline").read_bytes().split(b"\0")
    require(argv[-5:] == [os.fsencode(server), b"serve", os.fsencode(PEER_DIR), PEER_ADDRESS.encode(), b""],
            "unexpected endpoint process")
    require(own_ns(pid, "mnt") == own_ns("self", "mnt") and own_ns(pid, "pid") == own_ns("self", "pid")
            and own_ns(pid, "net") != own_ns("self", "net")
            and own_ns(pid, "net") != Path("/proc/1/root/proc/1/ns/net").stat().st_ino,
            "endpoint must run in its own network namespace inside the owned runtime")
    remote = ("nsenter", "-t", str(pid), "-n")
    links = []
    for prefix, name, addr in [((), "e2e-out", RUNTIME_ADDRESS), (remote, "e2e-in", PEER_ADDRESS)]:
        ip = (*prefix, "ip", "-j")
        net["require_no_default"](ip)
        link, = json.loads(output(*ip, "-d", "link", "show", "dev", name))
        require("UP" in link["flags"] and link["linkinfo"]["info_kind"] == "veth", f"wrong endpoint link: {link}")
        iface, = json.loads(output(*ip, "-4", "addr", "show", "dev", name))
        require([(a["local"], a["prefixlen"]) for a in iface["addr_info"]] == [(addr, 30)], "endpoint addressing")
        links.append(link)
    uplink, receiver = links
    require(uplink["link_index"] == receiver["ifindex"] and receiver["link_index"] == uplink["ifindex"],
            "veth peer mismatch")
    peer_links = json.loads(output(*remote, "ip", "-j", "link"))
    require({x["ifname"] for x in peer_links} == {"lo", "e2e-in"}, "unexpected endpoint interfaces")
    return dict(process=net["identity"](pid), netns=own_ns(pid, "net"),
                payload=hashlib.sha256((PEER_DIR / "payload.bin").read_bytes()).hexdigest())


def before(run, binaries, image, mode):
    _, _, agent = net["managed"]["verify_identity"](Path(run), Path(binaries))
    runtime = net["runtime"](agent)
    require(net["inventory"]() == ({}, set()), "private containerd must be empty")
    images = [r.split() for r in output(*net["CTR"], "images", "ls").splitlines()[1:]]
    require(any(r[0] == image and r[2] == image.split("@")[1] for r in images), "pinned image not imported")
    interfaces = json.loads(output("ip", "-j", "link"))
    links = {x["ifname"] for x in interfaces}
    require(any(x["ifname"] == "lo" and "UP" in x["flags"] for x in interfaces), "runtime loopback is down")
    net["require_no_default"](("ip", "-j"))
    if mode == "egress":
        require(links == {"lo", "e2e-out"}, "unowned runtime interfaces")
        runtime["endpoint"] = endpoint()
        with Path("egress-endpoint.json").open("x") as receipt:
            json.dump(runtime["endpoint"], receipt)
    else:
        require(mode == "avahi" and links == {"lo"}, "Avahi requires fresh loopback-only runtime")
    require(not output("ss", "-H", "-lnt", "sport = :8080"), "pre-existing runtime listener")
    print(json.dumps(runtime))


def write_project(app, image, mode):
    directory = Path(app)
    entitlements = [dict(type="network", mode="bridge")]
    if mode == "avahi":
        entitlements.append(dict(type="avahi"))
    else:
        require(mode == "egress", "unknown bridge case")
    service = Path(__file__).with_name("bridge_http.py").read_text()
    install = """import os, sys
from pathlib import Path
path = "/tmp/bridge_http.py"
Path(path).write_text(sys.argv[1])
os.execv(sys.executable, [sys.executable, "-I", path, "serve", "/tmp/bridge-file", "0.0.0.0"])
"""
    config = dict(appId=app, platform="linux", isolation="isolated", entitlements=entitlements)
    web = dict(image=image, command=["python3", "-I", "-c", install, service])
    for name, document in [("wendy.json", config), ("compose.yml", dict(services=dict(web=web)))]:
        with (directory / name).open("x") as f:
            json.dump(document, f)


def app_state(app, mode):
    row = net["service_network"](app, "web", bridge_internet=True)
    require(row["bridge"] == "wendy-" + hashlib.sha256(app.encode()).hexdigest()[:8], "foreign app bridge")
    marker = "wendy-bridge-internet:" + hashlib.sha256(f"wendy-{app}/{app}_web/eth0".encode()).hexdigest()
    rules = [shlex.split(line) for line in output("iptables", "-t", "filter", "-S", "WENDY-BRIDGE-INTERNET").splitlines()]
    grant = {("--comment", marker), ("-i", row["bridge"]), ("-s", row["ip"] + "/32"), ("-j", "ACCEPT")}
    require(any(grant.issubset(zip(rule, rule[1:])) for rule in rules), "missing bridge egress grant for app address")
    row["grant"] = marker
    row["listener"] = net["wait_for_offline_listener"](row)
    proc = Path("/proc") / str(row["process"][0]) / "root"
    if mode == "avahi":
        state = avahi_state(app)
        bus_socket = proc / "var/run/dbus/system_bus_socket"
        require(bus_socket.is_socket() and bus_socket.samefile(state / "proxy/system_bus_socket"), "foreign Avahi socket")
        row["busInode"] = bus_socket.stat().st_ino
    addresses = ["127.0.0.1", row["gateway"]]
    if mode == "egress":
        addresses.append(RUNTIME_ADDRESS)
        route, = json.loads(output("nsenter", "-t", str(row["process"][0]), "-n", "ip", "-j", "-4",
                                   "route", "get", PEER_ADDRESS))
        require((route["dev"], route["gateway"], route["prefsrc"]) == ("eth0", row["gateway"], row["ip"]),
                f"unexpected app egress route: {route}")
        row["endpointRoute"] = route
    for address in addresses:
        with socket.socket() as client:
            client.settimeout(2)
            result = client.connect_ex((address, 8080))
            require(result == errno.ECONNREFUSED, f"expected refusal at {address}:8080, got {result}")
    row["refused"] = addresses
    require(not output("ss", "-H", "-lnt", "sport = :8080"), "unexpected runtime listener")
    row["fileSHA256"] = hashlib.sha256((proc / "tmp/bridge-file/payload.bin").read_bytes()).hexdigest()
    Path(app, "network.json").write_text(json.dumps({"web": row}))
    print(json.dumps(row))


def avahi_state(app):
    key = hashlib.sha256((app + "_web").encode()).hexdigest()[:40]
    return Path("/run/wendy/avahi") / key


def bus_owner(path, executable):
    with socket.socket(socket.AF_UNIX) as client:
        client.settimeout(2)
        client.connect(str(path))
        pid, _, _ = struct.unpack("3i", client.getsockopt(socket.SOL_SOCKET, socket.SO_PEERCRED, 12))
    require(pid > 1 and Path(f"/proc/{pid}/exe").resolve().name == executable, f"foreign {executable} socket")
    return net["identity"](pid)


def receipt(app, nonce, location):
    row = json.loads(Path(app, "network.json").read_bytes())["web"]
    require(net["task"](app, "web")["process"] == row["process"], "replaced app")
    if location == "peer":
        saved = json.loads(Path("egress-endpoint.json").read_bytes())
        require(endpoint() == saved, "endpoint identity or file changed")
        directory, expected, source = PEER_DIR, saved["payload"], RUNTIME_ADDRESS
    else:
        require(location == "app", "unknown receipt location")
        directory = Path("/proc") / str(row["process"][0]) / "root/tmp/bridge-file"
        expected, source = row["fileSHA256"], row["ip"]
        state = avahi_state(app)
        daemon = int((state / "daemon-run/pid").read_text())
        require(Path(f"/proc/{daemon}/exe").resolve().name == "avahi-daemon" and
                net["ns"](daemon, "net") == row["netns"], "private Avahi daemon outside app network")
        helpers = dict(avahi=net["identity"](daemon), bus=bus_owner(state / "bus.sock", "dbus-daemon"),
                       proxy=bus_owner(state / "proxy/system_bus_socket", "xdg-dbus-proxy"))
        Path(app, "avahi-processes.json").write_text(json.dumps(helpers))
        print(json.dumps(helpers))
    records = [json.loads(line) for line in (directory / "requests.jsonl").read_text().splitlines()]
    challenges = [nonce]
    if location == "app":
        challenges.append(str(uuid.uuid5(uuid.UUID(nonce), "after withdrawal")))
    print(json.dumps(verify_journal(records, challenges, source, expected)))


def verify_journal(records, challenges, source, expected):
    matched = [r for r in records if r["nonce"] in challenges]
    require(matched == [dict(nonce=n, peer=source, bytes=65537, sha256=expected) for n in challenges],
            f"unexpected ordered server receipts: {matched}")
    return matched


if __name__ == "__main__":
    action, *args = sys.argv[1:]
    if action == "before":
        before(*args)
    elif action == "project":
        write_project(*args)
    elif action == "app":
        app_state(*args)
    elif action == "receipt":
        receipt(*args)
    elif action == "removed":
        app, = args
        net["retired"](app, True, services=("web",))
        require(not os.path.lexists(avahi_state(app)), "residual private Avahi stack")
        helpers = Path(app, "avahi-processes.json")
        if helpers.exists():
            for kind, saved in json.loads(helpers.read_bytes()).items():
                try:
                    current = net["identity"](saved[0])
                except FileNotFoundError:
                    continue
                require(current != saved, f"surviving private {kind}: {current}")
        net["main"]("empty")
    else:
        raise ValueError(action)
