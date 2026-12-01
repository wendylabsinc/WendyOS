"""Reconcile owned HTTP fixture tasks, images and private builder resources."""
import os
from pathlib import Path
import re
import socket
import struct
import subprocess
import sys

sys.path.insert(0, str(Path(__file__).resolve().parents[3] / "swift/Scripts"))
from E2ESourceBuildResources import ResourceChecks


def verify_docker_socket():
    with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as client:
        client.settimeout(3)
        client.connect("/run/docker.sock")
        pid, _, _ = struct.unpack("3i", client.getsockopt(socket.SOL_SOCKET, socket.SO_PEERCRED, 12))
    if not Path("/proc/self/ns/mnt").samefile(f"/proc/{pid}/ns/mnt"):
        raise ValueError("unexpected Docker namespace")


def check(app, ports, cleanup, roles=("fast", "slow"), *, single=False):
    if not re.fullmatch(r"e2e-[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}", app):
        raise ValueError(f"unexpected app ID {app}")
    # runDirect verified containerd. The local builder must also belong to
    # this namespace before either its preflight or its cleanup touches Docker.
    verify_docker_socket()
    os.environ["DOCKER_HOST"] = "unix:///run/docker.sock"

    names = {app + "_" + role for role in roles}
    tags = {app + "-" + role + ":latest" for role in roles}
    if single:
        names, tags = {app}, {app + ":latest"}
    builders = {app + suffix for suffix in ("", "-oci", "-mtls")}
    nodes = {"buildx_buildkit_" + builder + "0" for builder in builders}
    volumes = {name + "_state" for name in nodes}
    refs = {prefix + tag for tag in tags for prefix in ("", "localhost:5000/", "docker.io/library/")}

    def owns_image(ref):
        if roles == ("fast", "slow"):
            return ref.rsplit("/", 1)[-1] in tags
        return ref in refs

    checks = ResourceChecks(cleanup)
    checks.cache(app)
    checks.group(("docker", "buildx", "ls", "--format", "{{.Name}}"), builders.__contains__,
                 ("docker", "buildx", "rm"))
    # The fixture normally removes the group first through the public CLI.
    # Recover an exact partial deploy even if one member fell out of app inventory.
    checks.group(("ctr", "-n", "default", "tasks", "ls", "-q"), names.__contains__,
                 ("ctr", "-n", "default", "tasks", "rm", "--force"))
    checks.group(("ctr", "-n", "default", "containers", "ls", "-q"), names.__contains__,
                 ("ctr", "-n", "default", "containers", "rm"))
    for args, remove in [
        (("ctr", "-n", "default", "images", "ls", "-q"), ("ctr", "-n", "default", "images", "rm")),
        (("docker", "image", "ls", "--format", "{{.Repository}}:{{.Tag}}"), ("docker", "image", "rm")),
    ]:
        checks.group(args, owns_image, remove)
    checks.group(("docker", "ps", "-a", "--format", "{{.Names}}"), nodes.__contains__,
                 ("docker", "container", "rm", "--force"))
    checks.group(("docker", "volume", "ls", "-q"), volumes.__contains__, ("docker", "volume", "rm"))
    for port in ports:
        if subprocess.check_output(["ss", "-Hltn", f"sport = :{port}"], text=True, timeout=5).strip():
            checks.failures.append(f"HTTP listener remains on {port}")
    checks.finish()
    print(f"{'cleanup' if cleanup else 'preflight'}: absent {sorted(names)}, {sorted(tags)}, "
          f"builders {sorted(builders)}, their nodes/volumes, cache and listeners {ports}")


if __name__ == "__main__":
    mode, *args = sys.argv[1:]
    single = args[:1] == ["--single"]
    app, *ports = args[1:] if single else args
    if mode not in ("preflight", "cleanup"):
        raise ValueError(mode)
    roles = ("fast", "slow")
    if not single and ports[:1] == ["--compose-arguments"]:
        roles = ("greeter", "reporter")
        ports = ports[1:]
    if len(ports) != (1 if single else 2):
        raise ValueError("expected one single-container port or both service ports")
    check(app, [int(port) for port in ports], mode == "cleanup", roles, single=single)
