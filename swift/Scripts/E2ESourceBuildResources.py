"""Check the uniquely named local resources used by the source-build E2E fixture."""

import os
from pathlib import Path
import re
import shutil
import socket
import subprocess
import sys


class ResourceChecks:
    """Check absence before use and remove independent owned groups after use."""

    def __init__(self, cleanup):
        self.cleanup = cleanup
        self.failures = []

    def cache(self, app):
        cache = Path.home() / ("cache-" + app)
        if self.cleanup and os.path.lexists(cache):
            try:
                shutil.rmtree(cache)
            except OSError as error:
                self.failures.append(f"remove {cache}: {error}")
        if os.path.lexists(cache):
            self.failures.append(f"unexpected cache: {cache}")

    def inventory(self, list_command, owns):
        try:
            names = subprocess.check_output(list_command, text=True).splitlines()
        except (OSError, subprocess.CalledProcessError) as error:
            self.failures.append(f"list with {' '.join(list_command)}: {error}")
            return []
        return [name for name in names if owns(name)]

    def group(self, list_command, owns, remove_command=None):
        remaining = self.inventory(list_command, owns)
        if self.cleanup and remaining and remove_command:
            for name in remaining:
                try:
                    subprocess.run([*remove_command, name], check=True)
                except (OSError, subprocess.CalledProcessError) as error:
                    self.failures.append(f"remove {name} with {' '.join(remove_command)}: {error}")
            remaining = self.inventory(list_command, owns)
        if remaining:
            self.failures.append(f"unexpected resources in {' '.join(list_command)}: {', '.join(remaining)}")

    def finish(self):
        if self.failures:
            raise RuntimeError("\n".join(self.failures))


def check_resources(app, peer, *, cleanup, ports):
    if not re.fullmatch(r"e2e-src-[a-z0-9-]+", app) or peer not in (None, app + "-peer"):
        raise ValueError("expected the source-build fixture app and its peer")
    checks = ResourceChecks(cleanup)
    checks.cache(app)
    apps = {app} if peer is None else {app, peer}
    tags = {name + ":latest" for name in apps}
    builders = {app + suffix for suffix in ("", "-oci", "-mtls")}
    nodes = {"buildx_buildkit_" + name + "0" for name in builders}
    volumes = {name + "_state" for name in nodes}

    def owned_image(ref):
        return ref.rsplit("/", 1)[-1] in tags

    checks.group(
        ("docker", "buildx", "ls", "--format", "{{.Name}}"),
        builders.__contains__, ("docker", "buildx", "rm"),
    )
    checks.group(
        ("ctr", "-n", "default", "images", "ls", "-q"),
        owned_image, ("ctr", "-n", "default", "images", "rm"),
    )
    checks.group(
        ("docker", "image", "ls", "--format", "{{.Repository}}:{{.Tag}}"),
        owned_image, ("docker", "image", "rm"),
    )
    checks.group(("ctr", "-n", "default", "containers", "ls", "-q"), apps.__contains__)
    checks.group(("docker", "ps", "-a", "--format", "{{.Names}}"), nodes.__contains__)
    checks.group(("docker", "volume", "ls", "-q"), volumes.__contains__)
    for port in ports:
        try:
            with socket.socket() as listener:
                listener.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
                listener.bind(("0.0.0.0", port))
        except OSError as error:
            checks.failures.append(f"port {port}: {error}")
    checks.finish()


def check_stagefile_resources(app, *, cleanup):
    if not re.fullmatch(r"e2e-stage-[a-z0-9-]+", app):
        raise ValueError("expected the Stagefile fixture app")
    services = ("api", "worker", "extra")
    tags = {f"{app}-{service}:latest" for service in services}
    probes = {f"{app}-check-{service}" for service in services}
    node = f"buildx_buildkit_{app}0"
    checks = ResourceChecks(cleanup)
    checks.cache(app)
    checks.group(("docker", "ps", "-a", "--format", "{{.Names}}"),
                 probes.__contains__, ("docker", "container", "rm", "--force"))
    checks.group(("docker", "image", "ls", "--format", "{{.Repository}}:{{.Tag}}"),
                 tags.__contains__, ("docker", "image", "rm"))
    checks.group(("docker", "buildx", "ls", "--format", "{{.Name}}"),
                 {app}.__contains__, ("docker", "buildx", "rm"))
    # Buildx may have failed after creating its node or volume.
    checks.group(("docker", "ps", "-a", "--format", "{{.Names}}"),
                 {node}.__contains__, ("docker", "container", "rm", "--force"))
    checks.group(("docker", "volume", "ls", "-q"),
                 {node + "_state"}.__contains__, ("docker", "volume", "rm"))
    checks.finish()


if __name__ == "__main__":
    try:
        if len(sys.argv) == 4 and sys.argv[1] == "stagefile":
            _, _, app, mode = sys.argv
            if mode not in ("preflight", "cleanup"):
                sys.exit(f"unknown resource check mode: {mode}")
            check_stagefile_resources(app, cleanup=mode == "cleanup")
        else:
            if len(sys.argv) == 3:
                app, mode = sys.argv[1:]
                peer, ports = None, ()
            else:
                app, peer, mode, first_port, second_port = sys.argv[1:]
                ports = (int(first_port), int(second_port))
            if mode not in ("preflight", "cleanup"):
                sys.exit(f"unknown resource check mode: {mode}")
            check_resources(app, peer, cleanup=mode == "cleanup", ports=ports)
    except RuntimeError as error:
        sys.exit(str(error))
