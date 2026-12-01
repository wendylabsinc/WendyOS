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


def check_resources(app, peer, *, cleanup, ports, native_layers=False, service_recovery=False):
    if not re.fullmatch(r"e2e-src-[a-z0-9-]+", app) or peer not in (None, app + "-peer"):
        raise ValueError("expected the source-build fixture app and its peer")
    if (native_layers or service_recovery) and (peer is None or len(ports) != 2 or ports[0] == ports[1]):
        raise ValueError("expected the fixture peer and two distinct ports")
    if service_recovery:
        if not re.fullmatch(r"e2e-src-[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}", app):
            raise ValueError("expected a UUID-scoped service group")
        ports = (*ports, ports[0] + 1, ports[0] + 2)
        if len(set(ports)) != 4:
            raise ValueError("expected three distinct service ports and a peer port")
    if any(not 1 <= port <= 65535 for port in ports):
        raise ValueError("expected ports in the range 1 to 65535")
    checks = ResourceChecks(cleanup)
    checks.cache(app)
    apps = {app} if peer is None else {app, peer}
    tags = {name + ":latest" for name in apps}
    builders = {app + suffix for suffix in ("", "-oci", "-mtls")}
    nodes = {"buildx_buildkit_" + name + "0" for name in builders}
    volumes = {name + "_state" for name in nodes}

    native_refs = tags | {"docker.io/library/" + tag for tag in tags}

    if service_recovery:
        for role in ("api", "backend", "worker"):
            apps.add(app + "_" + role)
            tag = f"{app}-{role}:latest"
            native_refs.update({tag, "docker.io/library/" + tag, "localhost:5000/" + tag})
        checks.group(("ctr", "-n", "default", "tasks", "ls", "-q"), apps.__contains__,
                     ("ctr", "-n", "default", "tasks", "rm", "--force"))
        checks.group(("ctr", "-n", "default", "containers", "ls", "-q"), apps.__contains__,
                     ("ctr", "-n", "default", "containers", "rm"))

    def owned_image(ref):
        if native_layers or service_recovery:
            return ref in native_refs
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
    if not service_recovery:
        checks.group(("ctr", "-n", "default", "containers", "ls", "-q"), apps.__contains__)
    checks.group(("docker", "ps", "-a", "--format", "{{.Names}}"), nodes.__contains__,
                 ("docker", "container", "rm", "--force") if native_layers or service_recovery else None)
    checks.group(("docker", "volume", "ls", "-q"), volumes.__contains__,
                 ("docker", "volume", "rm") if native_layers or service_recovery else None)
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
            args = sys.argv[1:]
            native_layers = args[:1] == ["native-layers"]
            service_recovery = args[:1] == ["service-recovery"]
            if native_layers or service_recovery:
                args = args[1:]
            if len(args) == 2 and not (native_layers or service_recovery):
                app, mode = args
                peer, ports = None, ()
            elif len(args) == 5:
                app, peer, mode, first_port, second_port = args
                ports = (int(first_port), int(second_port))
            else:
                sys.exit("expected app and mode, or app, peer, mode and two ports")
            if mode not in ("preflight", "cleanup"):
                sys.exit(f"unknown resource check mode: {mode}")
            check_resources(app, peer, cleanup=mode == "cleanup", ports=ports,
                            native_layers=native_layers, service_recovery=service_recovery)
    except RuntimeError as error:
        sys.exit(str(error))
