"""Check the uniquely named local resources used by the source-build E2E fixture."""

import os
from pathlib import Path
import re
import shutil
import socket
import subprocess
import sys


def check_resources(app, peer, *, cleanup, ports):
    if not re.fullmatch(r"e2e-src-[a-z0-9-]+", app) or peer not in (None, app + "-peer"):
        raise ValueError("expected the source-build fixture app and its peer")
    failures = []
    cache = Path.home() / ("cache-" + app)
    if cleanup and os.path.lexists(cache):
        try:
            shutil.rmtree(cache)
        except OSError as error:
            failures.append(f"remove {cache}: {error}")
    if os.path.lexists(cache):
        failures.append(f"unexpected cache: {cache}")

    def inventory(list_command, owns):
        try:
            names = subprocess.check_output(list_command, text=True).splitlines()
        except (OSError, subprocess.CalledProcessError) as error:
            failures.append(f"list with {' '.join(list_command)}: {error}")
            return []
        return [name for name in names if owns(name)]

    def check_group(list_command, owns, remove_command=None):
        remaining = inventory(list_command, owns)
        if cleanup and remaining and remove_command:
            for name in remaining:
                try:
                    subprocess.run([*remove_command, name], check=True)
                except (OSError, subprocess.CalledProcessError) as error:
                    failures.append(f"remove {name} with {' '.join(remove_command)}: {error}")
            remaining = inventory(list_command, owns)
        if remaining:
            failures.append(f"unexpected resources in {' '.join(list_command)}: {', '.join(remaining)}")

    apps = {app} if peer is None else {app, peer}
    tags = {name + ":latest" for name in apps}
    builders = {app + suffix for suffix in ("", "-oci", "-mtls")}
    nodes = {"buildx_buildkit_" + name + "0" for name in builders}
    volumes = {name + "_state" for name in nodes}

    def owned_image(ref):
        return ref.rsplit("/", 1)[-1] in tags

    check_group(
        ("docker", "buildx", "ls", "--format", "{{.Name}}"),
        builders.__contains__, ("docker", "buildx", "rm"),
    )
    check_group(
        ("ctr", "-n", "default", "images", "ls", "-q"),
        owned_image, ("ctr", "-n", "default", "images", "rm"),
    )
    check_group(
        ("docker", "image", "ls", "--format", "{{.Repository}}:{{.Tag}}"),
        owned_image, ("docker", "image", "rm"),
    )
    check_group(("ctr", "-n", "default", "containers", "ls", "-q"), apps.__contains__)
    check_group(("docker", "ps", "-a", "--format", "{{.Names}}"), nodes.__contains__)
    check_group(("docker", "volume", "ls", "-q"), volumes.__contains__)
    for port in ports:
        try:
            with socket.socket() as listener:
                listener.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
                listener.bind(("0.0.0.0", port))
        except OSError as error:
            failures.append(f"port {port}: {error}")
    if failures:
        raise RuntimeError("\n".join(failures))


if __name__ == "__main__":
    if len(sys.argv) == 3:
        app, mode = sys.argv[1:]
        peer, ports = None, ()
    else:
        app, peer, mode, first_port, second_port = sys.argv[1:]
        ports = (int(first_port), int(second_port))
    if mode not in ("preflight", "cleanup"):
        sys.exit(f"unknown resource check mode: {mode}")
    try:
        check_resources(app, peer, cleanup=mode == "cleanup", ports=ports)
    except RuntimeError as error:
        sys.exit(str(error))
