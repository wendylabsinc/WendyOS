"""Private containerd observations for the Humble talker/listener E2E scenario."""

import hashlib
import json
import os
from pathlib import Path
import platform
import re
import shutil
import socket
import struct
import subprocess
import sys
import time

CTR = ["ctr", "--address", "/run/containerd/containerd.sock", "-n", "default"]
DOCKER = ["docker", "--host", "unix:///run/docker.sock"]
SIDECAR = "wendy-ros2-cli-sidecar-cyclonedds"
RMW = "rmw_cyclonedds_cpp"
BASE = "sha256:7bea3d9aa2483d3ca34c8e30d921b79273b0913bd7dc64bebf51d082b5d107e4"
EXAMPLE = Path(__file__).resolve().parents[2] / "Examples/ROS2"


def require(condition, message):
    if not condition:
        raise RuntimeError(message)


def run(*args):
    return subprocess.check_output(args, text=True, timeout=90).strip()


def info(container):
    return json.loads(run(*CTR, "containers", "info", container))


def tasks():
    rows = run(*CTR, "tasks", "ls").splitlines()[1:]
    return {name: (int(pid), state) for name, pid, state in (row.split() for row in rows)}


def pid_of(container):
    pid, state = tasks()[container]
    require(state == "RUNNING" and pid > 1, f"{container}: {pid}, {state}")
    return pid


def inventory():
    def lines(*command):
        return sorted(run(*command).splitlines())

    return {
        "tasks": sorted(run(*CTR, "tasks", "ls").splitlines()[1:]),
        "containers": lines(*CTR, "containers", "ls", "-q"),
        "images": sorted(" ".join(row.split()[:3:2]) for row in
                         run(*CTR, "images", "ls").splitlines()[1:]),
        "builders": lines(*DOCKER, "buildx", "ls", "--format", "{{.Name}}"),
        "dockerContainers": lines(*DOCKER, "ps", "-a", "--format", "{{.Names}} {{.ID}}"),
        "dockerImages": lines(*DOCKER, "image", "ls", "--format", "{{.Repository}}:{{.Tag}} {{.ID}}"),
        "volumes": lines(*DOCKER, "volume", "ls", "-q"),
    }


def verify_device_bus(run_dir):
    # The verified managed Agent listens on this namespace's loopback. The
    # runtime that creates host-network tasks must live in it too.
    namespace = Path("/proc/self/ns/net")
    require(not namespace.samefile("/proc/1/ns/net"), "device bus shares the guest init network")
    require(Path("/proc/self/ns/pid").samefile("/proc/1/ns/pid"), "device bus requires the guest PID namespace")
    agent_pid = int((Path(run_dir) / "managed-agent/pid").read_text())
    require(agent_pid > 1 and namespace.samefile(f"/proc/{agent_pid}/ns/net"), "unexpected Agent network")
    with socket.socket(socket.AF_UNIX) as client:
        client.connect("/run/containerd/containerd.sock")
        pid, uid, _ = struct.unpack("3i", client.getsockopt(socket.SOL_SOCKET, socket.SO_PEERCRED, 12))
    require(pid > 1 and uid == 0 and Path(f"/proc/{pid}/comm").read_text().strip() == "containerd"
            and namespace.samefile(f"/proc/{pid}/ns/net"), "unexpected containerd network")
    links = json.loads(run("ip", "-json", "link", "show"))
    require(len(links) == 1 and links[0]["ifname"] == "lo" and {"LOOPBACK", "UP"} <= set(links[0]["flags"]),
            "device bus requires an active loopback and no other interface")
    print("Private device bus:", os.readlink(namespace))


def prepare(app, device_bus=False):
    require(platform.machine() == "aarch64", "requires an ARM64 guest")
    # The managed-Agent verifier already checked the Agent and containerd. The
    # source build also needs a private local Docker daemon.
    with socket.socket(socket.AF_UNIX) as client:
        client.connect("/run/docker.sock")
        pid, _, _ = struct.unpack("3i", client.getsockopt(socket.SOL_SOCKET, socket.SO_PEERCRED, 12))
    require(Path("/proc/self/ns/mnt").samefile(f"/proc/{pid}/ns/mnt"), "unexpected dockerd namespace")
    require(Path(f"/proc/{pid}/comm").read_text().strip() == "dockerd", "unexpected Docker peer")
    for path in (Path.cwd(), Path(run(*DOCKER, "info", "--format", "{{.DockerRootDir}}"))):
        free = shutil.disk_usage(path).free
        print(f"{path}: {free} free bytes")
        require(free >= 12 * 1024**3, "insufficient private build space")
    before = inventory()
    print(json.dumps(before, sort_keys=True))
    if device_bus:
        require(not before["containers"] and not before["tasks"] and not before["images"],
                "device bus requires an empty private containerd runtime")
    require(any(row.startswith("moby/buildkit:buildx-stable-1 ") for row in before["dockerImages"]),
            "warm the private Docker cache with moby/buildkit:buildx-stable-1 before this scenario")
    require(not any(app in row for rows in before.values() for row in rows), "owned name collision")
    # Resolving nodes can reap stale sidecars. Never query another app's ROS graph.
    for name in before["containers"]:
        labels = info(name)["Labels"] or {}
        require(not name.startswith("wendy-ros2-") and not any("ros2" in k for k in labels),
                "ROS runtime already in use: " + name)
    require(not (Path("/run/wendy/shm") / app).exists(), "shared memory path already exists")
    manifest = Path(app, "wendy.json")
    if device_bus:
        Path(app).mkdir()
        for service in ("talker", "listener"):
            shutil.copytree(EXAMPLE / service, Path(app, service))
        config = {
            "platform": "linux", "version": "1.0.0",
            "entitlements": [{"type": "network", "mode": "host"}],
            "frameworks": {"ros2": {"scope": "device", "domainId": 42, "rmw": RMW, "distro": "humble"}},
            "services": {"talker": {"context": "./talker"},
                         "listener": {"context": "./listener", "dependsOn": ["talker"]}},
        }
    else:
        shutil.copytree(EXAMPLE, app)
        config = json.loads(manifest.read_text())
    config["appId"] = app
    manifest.write_text(json.dumps(config))
    for service in ("talker", "listener"):
        stage = Path(app, service, "build.stagefile.yaml")
        lock = stage.with_name("build.stagefile.lock.yaml").read_text().splitlines()
        require("sourceHash: sha256:" + hashlib.sha256(stage.read_bytes()).hexdigest() in lock and
                "ros:humble: " + BASE in [line.strip() for line in lock], "unexpected example lock")
    Path(app, "inventory.json").write_text(json.dumps(before))


def service_info(app, service, device_bus=False):
    name = f"{app}_{service}"
    data = info(name)
    labels = data["Labels"]
    require(labels["sh.wendy/app.id"] == app and labels["sh.wendy/service"] == service, f"{name}: incorrect owner")
    if device_bus:
        require(labels.get("sh.wendy/entitlement.network") == "mode=host" and not labels.get("sh.wendy/isolation"),
                f"{name}: incorrect device-bus entitlement or group isolation")
        namespaces = data["Spec"]["linux"]["namespaces"]
        require(isinstance(namespaces, list) and any(ns["type"] == "ipc" for ns in namespaces)
                and all(ns["type"] != "network" for ns in namespaces), f"{name}: incorrect host-network spec")
    else:
        require(labels["sh.wendy/isolation"] == "shared-ipc", f"{name}: incorrect shared isolation")
    require("sh.wendy/entitlement.ros2" in labels, f"{name}: missing ROS graph identity")
    require(data["Image"] == f"localhost:5000/{app}-{service}:latest", f"{name}: unexpected image")
    pid = pid_of(name)
    env = dict(item.split("=", 1) for item in Path(f"/proc/{pid}/environ").read_bytes().decode().split("\0") if item)
    require(env.get("RMW_IMPLEMENTATION") == RMW and env.get("ROS_DOMAIN_ID") == "42" and
            env.get("ROS_LOCALHOST_ONLY") == "1", f"{name}: incorrect DDS environment")
    return pid, env, data["Image"]


def record_image(image, pid, packages=None):
    # Compare the actual app image's uncompressed base layers with the ARM64
    # child of the example lock. Compression can change in transit to the Agent.
    entries = [row.split() for row in run(*CTR, "images", "ls").splitlines()[1:]]
    digest, = [row[2] for row in entries if row[0] == image]
    manifest = json.loads(run(*CTR, "content", "get", digest))
    if "manifests" in manifest:
        child, = [m for m in manifest["manifests"] if m.get("platform", {}).get("os") == "linux"
                  and m["platform"].get("architecture") == "arm64"]
        manifest = json.loads(run(*CTR, "content", "get", child["digest"]))
    config = json.loads(run(*CTR, "content", "get", manifest["config"]["digest"]))
    require((config["os"], config["architecture"]) == ("linux", "arm64"), "wrong runtime platform")
    layers = config["rootfs"]["diff_ids"][:10]
    fingerprint = hashlib.sha256("\n".join(layers).encode()).hexdigest()
    require(fingerprint == "26a2b6217d742f39e84303f9afa0ceef72f29df0d1a1ba6be2e0089e3fe48eae",
            f"{image}: runtime layers differ from the locked ARM64 Humble base")
    print(image, digest, manifest["config"]["digest"], fingerprint)
    if packages is None:
        print(run("dpkg-query", f"--admindir=/proc/{pid}/root/var/lib/dpkg", "-W",
                  "ros-humble-demo-nodes-cpp", "ros-humble-rmw-cyclonedds-cpp"))
        return
    installed = run("dpkg-query", f"--admindir=/proc/{pid}/root/var/lib/dpkg", "-W",
                    "-f=${binary:Package} ${Version} ${Architecture} ${Status}\\n", *packages)
    print(installed)
    require(len(installed.splitlines()) == len(packages) and
            all(line.endswith(" arm64 install ok installed") for line in installed.splitlines()),
            "missing ARM64 ROS packages")
    return {"image": image, "digest": digest, "base": BASE, "packages": installed}


def task_birth(app, role):
    pid = pid_of(app + "_" + role)
    ticks = int(Path(f"/proc/{pid}/stat").read_text().rsplit(")", 1)[1].split()[19])
    return pid, ticks


def services(app, device_bus=False):
    if device_bus:
        initial = [task_birth(app, role) for role in ("talker", "listener")]
    talker, _, publisher_image = service_info(app, "talker", device_bus)
    listener, _, subscriber_image = service_info(app, "listener", device_bus)
    record_image(publisher_image, talker)
    record_image(subscriber_image, listener)
    require(talker != listener, "service process identities must differ")
    if device_bus:
        require(all(Path("/proc/self/ns/net").samefile(f"/proc/{pid}/ns/net") for pid in (talker, listener)),
                "both services must use the private device network")
        require(not Path(f"/proc/{talker}/ns/ipc").samefile(f"/proc/{listener}/ns/ipc"), "unexpected shared IPC")
        final = [task_birth(app, role) for role in ("talker", "listener")]
        require(initial == final and [p for p, _ in final] == [talker, listener], "services changed during inspection")
        for pid, ticks in final:
            print(f"task {pid} start {ticks} net {os.readlink(Path(f'/proc/{pid}/ns/net'))}"
                  f" ipc {os.readlink(Path(f'/proc/{pid}/ns/ipc'))}")
    else:
        for path in ("ns/net", "ns/ipc", "root/dev/shm"):
            require(Path(f"/proc/{talker}/{path}").samefile(f"/proc/{listener}/{path}"), "unshared " + path)
    print("Service PIDs:", talker, listener)
    print("\n".join(inventory()["images"]))


# A live observer in the app namespaces survives deletion of both services.
# Each sample is replaced atomically, carries its clock and includes the observer itself.
OBSERVER = """
import json, os, sys, time
from pathlib import Path
import rclpy
rclpy.init()
node = rclpy.create_node(sys.argv[1])
while rclpy.ok():
    rclpy.spin_once(node, timeout_sec=0.2)
    names = sorted((ns.rstrip('/') + '/' + name) for name, ns in node.get_node_names_and_namespaces())
    Path('/tmp/graph.new').write_text(json.dumps([time.monotonic(), names]))
    os.replace('/tmp/graph.new', '/tmp/graph.json')
"""


def observe(app, departed, device_bus=False):
    observer = app + "-observer"
    node = observer.replace("-", "_")
    anchor_names = {app + "_talker", app + "_listener"}
    pid_file = Path(app, "observer-process")
    def identity():
        pid = pid_of(observer)
        # Field 22 is Linux process start time, after the parenthesized comm.
        started = Path(f"/proc/{pid}/stat").read_text().rsplit(")", 1)[1].split()[19]
        return [pid, started]
    if not departed:
        sidecar = info(SIDECAR)
        labels = sidecar["Labels"]
        require(labels["sh.wendy/ros2.anchor.id"] in anchor_names and
                labels["sh.wendy/ros2.rmw"] == RMW, "incorrect sidecar owner")
        anchor, env, image = service_info(app, "talker", device_bus)
        args = []
        for key in ("ROS_DOMAIN_ID", "RMW_IMPLEMENTATION", "ROS_LOCALHOST_ONLY", "CYCLONEDDS_URI"):
            if key in env:
                args.append(key + "=" + env[key])
        run(*CTR, "run", "-d", "--null-io", "--label", "e2e.observer=" + app,
            "--with-ns", f"network:/proc/{anchor}/ns/net", "--with-ns", f"ipc:/proc/{anchor}/ns/ipc",
            image, observer, "/usr/bin/env", *args, "/bin/bash", "-c",
            'source /opt/ros/humble/setup.bash && exec python3 -c "$1" "$2"', "_", OBSERVER, node)
        pid_file.write_text(json.dumps(identity()))
    process = json.loads(pid_file.read_text())
    require(identity() == process and info(observer)["Labels"]["e2e.observer"] == app, "observer replaced")
    pid = process[0]
    graph = Path(f"/proc/{pid}/root/tmp/graph.json")
    since, names = wait_for_graph(graph, node, departed)
    print(f"observer pid {pid}, sample {since}, nodes {names}")


def wait_for_graph(graph, node, departed):
    start = time.monotonic()
    quiet_since = previous = None
    names = []
    while time.monotonic() - start < 35:
        if graph.exists():
            stamp, names = json.loads(graph.read_text())
            current = start <= stamp <= time.monotonic() and time.monotonic() - stamp < 1
            if current and "/" + node in names:
                peers = {"/talker", "/listener"}.intersection(names)
                if not departed and len(peers) == 2:
                    return stamp, names
                if departed and not peers:
                    if quiet_since is None or previous is None or stamp - previous >= 1:
                        quiet_since = stamp
                    if stamp - quiet_since >= 3:
                        return stamp, names
                    previous = stamp
                else:
                    quiet_since = None
            else:
                quiet_since = None
        else:
            quiet_since = None
        time.sleep(0.2)
    raise RuntimeError(f"observer failed to see expected graph transition, last nodes {names}")


def cleanup(app):
    before = json.loads(Path(app, "inventory.json").read_text())
    failures = []

    def attempt(action):
        try:
            action()
        except Exception as error:
            failures.append(str(error))

    def drop(name):
        if name not in run(*CTR, "containers", "ls", "-q").splitlines():
            return
        labels = info(name)["Labels"]
        if name == SIDECAR:
            require(labels.get("sh.wendy/ros2.anchor.id") in {app + "_talker", app + "_listener"} and
                    labels.get("sh.wendy/ros2.sidecar") == "humble", "foreign app sidecar")
        elif name == app + "-observer":
            require(labels.get("e2e.observer") == app, "foreign observer")
        else:
            require(labels.get("sh.wendy/app.id") == app and
                    name == app + "_" + labels.get("sh.wendy/service", ""), "foreign service")
        if name in tasks():
            run(*CTR, "tasks", "delete", "--force", name)
        run(*CTR, "containers", "delete", name)

    # Wendy handles normal app removal. A failed deploy/remove may have left
    # only part of the group. Fall back to exact IDs and ownership labels.
    for name in (app + "-observer", SIDECAR, app + "_listener", app + "_talker"):
        attempt(lambda: drop(name))

    def remove_if_present(name, listing, delete):
        if name in run(*listing).splitlines():
            run(*delete, name)

    for suffix in ("", "-oci", "-mtls"):
        attempt(lambda: remove_if_present(app + suffix, [*DOCKER, "buildx", "ls", "--format", "{{.Name}}"],
                                          [*DOCKER, "buildx", "rm"]))
        builder_container = "buildx_buildkit_" + app + suffix + "0"
        attempt(lambda: remove_if_present(builder_container, [*DOCKER, "ps", "-a", "--format", "{{.Names}}"],
                                          [*DOCKER, "container", "rm", "--force"]))
        attempt(lambda: remove_if_present(builder_container + "_state", [*DOCKER, "volume", "ls", "-q"],
                                          [*DOCKER, "volume", "rm"]))
    for role in ("talker", "listener"):
        tag = f"{app}-{role}:latest"
        attempt(lambda: remove_if_present("localhost:5000/" + tag, [*CTR, "images", "ls", "-q"], [*CTR, "images", "rm"]))
        attempt(lambda: remove_if_present(tag, [*DOCKER, "image", "ls", "--format", "{{.Repository}}:{{.Tag}}"],
                                          [*DOCKER, "image", "rm"]))
    # The agent creates this exact directory for shared IPC. Only remove an
    # empty directory once both of the fixture's service containers are gone.
    def remove_shm():
        path = Path("/run/wendy/shm") / app
        if path.exists():
            remaining = run(*CTR, "containers", "ls", "-q").splitlines()
            require(not {app + "_listener", app + "_talker"}.intersection(remaining), "app still present")
            path.rmdir()
    attempt(remove_shm)
    final = inventory()
    print(json.dumps(final, sort_keys=True))
    require(not failures and final == before, f"cleanup errors {failures}, expected {before}, got {final}")


if __name__ == "__main__":
    app, phase, *arguments = sys.argv[1:]
    require(len(arguments) == int(phase == "device-bus-prepare"), "unexpected phase arguments")
    require(re.fullmatch(r"e2e-ros-[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}", app), "invalid fixture ID")
    if phase == "device-bus-prepare":
        run_dir, = arguments
        verify_device_bus(run_dir)
        prepare(app, device_bus=True)
    elif phase == "device-bus-services":
        services(app, device_bus=True)
    elif phase == "device-bus-observe":
        observe(app, departed=False, device_bus=True)
    elif phase in ("observe", "departed"):
        observe(app, departed=phase == "departed")
    else:
        {"prepare": prepare, "services": services, "cleanup": cleanup}[phase](app)
