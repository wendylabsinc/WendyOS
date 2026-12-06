"""Start a private Linux Wendy Agent for each simulated device."""

import csv
import hashlib
import io
import json
import os
import re
import subprocess
import tempfile
import threading
import uuid
from contextlib import ExitStack
from pathlib import Path

from .scene_remote import REMOTE_PORT, STATUS_PORT, RemoteReceiver

PORT = "50051"
INPUT_URL = "http://127.0.0.1:18080"
# Same nested-runc capability set as integration/agentvm/verify.py.
RUNTIME_CAPS = ("CHOWN", "DAC_OVERRIDE", "FSETID", "FOWNER", "MKNOD", "NET_RAW",
                "SETGID", "SETUID", "SETFCAP", "SETPCAP", "NET_BIND_SERVICE", "KILL",
                "AUDIT_WRITE", "SYS_ADMIN", "NET_ADMIN", "SYS_CHROOT")


def run(*argv, timeout=30, check=True, **kwargs):
    result = subprocess.run(argv, capture_output=True, text=True, timeout=timeout, check=False, **kwargs)
    if check and result.returncode:
        detail = result.stderr.strip() or result.stdout.strip()
        raise RuntimeError(f"{argv[0]} {argv[1]} failed ({result.returncode}): {detail}")
    return result


def bind_readonly(path, destination):
    # Docker parses --mount as CSV, including paths containing spaces and commas.
    value = io.StringIO()
    csv.writer(value, lineterminator="\n").writerow(
        ["type=bind", f"src={path}", f"dst={destination}", "readonly"]
    )
    return value.getvalue().rstrip("\n")


def digest(path):
    sha = hashlib.sha256()
    with path.open("rb") as stream:
        for block in iter(lambda: stream.read(1024 * 1024), b""):
            sha.update(block)
    return sha.hexdigest()


class AgentNode:
    """One running agent reachable at a host loopback gRPC endpoint."""

    def __init__(self, entity_id, hostname, container, probe_binary, expected_digest):
        self.entity_id = entity_id
        self.hostname = hostname
        self.container = container
        self.probe_binary = probe_binary
        self.expected_digest = expected_digest
        self.endpoint = None
        self.remote = None
        self.readiness = None
        self.closed = False

    def probe(self):
        if self.closed:
            raise RuntimeError(f"{self.entity_id} agent is closed")
        info = json.loads(run(self.probe_binary, self.endpoint, timeout=50).stdout)
        if info["hostname"] != self.hostname or info["binary_sha256"] != self.expected_digest:
            raise RuntimeError(f"{self.entity_id}: GetAgentVersion returned a different hostname or agent build")
        return {**info, "entity": self.entity_id, "container": self.container, "endpoint": self.endpoint}

    def close(self):
        if self.closed:
            return
        removed = run("docker", "rm", "--force", "--volumes", self.container, check=False)
        if removed.returncode and "No such container" not in removed.stderr:
            raise RuntimeError(f"removing {self.container}: {removed.stderr.strip()}")
        self.closed = True


class AgentNodes:
    """Own the bridge, disposable state, and builds shared by a scene session."""

    def __init__(self, agent_binary=None, image=None, *, repo_root=None, probe_binary=None):
        self.agent_binary = Path(agent_binary).expanduser().resolve() if agent_binary else None
        self.probe_binary = Path(probe_binary).expanduser().resolve() if probe_binary else None
        self.repo = Path(repo_root).expanduser().resolve() if repo_root else None
        self.image = image
        self.nodes = {}
        self.nodes_lock = threading.Lock()
        self.stack = ExitStack()
        self.network = "wendy-scene-" + uuid.uuid4().hex[:16]
        self.active = False
        self.security_options = []

    def __enter__(self):
        if self.active:
            raise RuntimeError("agent session is already open")
        try:
            self._prepare_builds()
            if self.image is None:
                self.image = self._runtime_image()
            # runc creates and mounts namespaces inside this Docker node. The
            # standard Docker AppArmor policy denies those private mounts.
            options = json.loads(run("docker", "info", "--format", "{{json .SecurityOptions}}").stdout)
            if any("apparmor" in opt for opt in options or []):
                self.security_options = ["--security-opt", "apparmor=unconfined"]
            self.expected_digest = digest(self.agent_binary)
            run("docker", "network", "create", "--driver", "bridge", "--opt",
                "com.docker.network.bridge.enable_ip_masquerade=false", self.network)
            self.stack.callback(run, "docker", "network", "rm", self.network)
            self.active = True
            return self
        except BaseException:
            self.stack.close()
            raise

    def _runtime_image(self):
        here = Path(__file__).resolve().parent
        dockerfile = here / "agent.Dockerfile"
        context = here.parents[1] / "integration/agentvm"
        sources = (dockerfile, context / "preflight.py", context / "entrypoint.sh")
        revision = hashlib.sha256(b"".join(path.read_bytes() for path in sources)).hexdigest()[:20]
        image = f"wendy-scene-runtime:{revision}"
        if run("docker", "image", "inspect", image, "--format", "{{.Id}}", check=False).returncode:
            run("docker", "build", "--tag", image, "--file", dockerfile, context, timeout=900)
        return image

    def _prepare_builds(self):
        for path in (self.agent_binary, self.probe_binary):
            if path and (not path.is_file() or not os.access(path, os.X_OK)):
                raise ValueError(f"expected an executable file: {path}")
        if self.agent_binary and self.probe_binary:
            return
        if self.repo is None:
            self.repo = next((p for p in Path(__file__).resolve().parents
                              if (p / "go/cmd/wendy-agent/main.go").is_file()), None)
        if self.repo is None or not (self.repo / "go.mod").is_file():
            raise ValueError("provide repo_root for a source build or supply both agent_binary and probe_binary")
        build_dir = Path(self.stack.enter_context(tempfile.TemporaryDirectory(prefix="wendy-scene-agent-")))
        if not self.agent_binary:
            arch = run("docker", "version", "--format", "{{.Server.Arch}}").stdout.strip()
            arch = {"aarch64": "arm64", "x86_64": "amd64"}.get(arch, arch)
            self.agent_binary = build_dir / "wendy-agent"
            run("go", "build", "-o", self.agent_binary, "./go/cmd/wendy-agent", cwd=self.repo,
                env=dict(os.environ, CGO_ENABLED="0", GOOS="linux", GOARCH=arch), timeout=900)
        if not self.probe_binary:
            self.probe_binary = build_dir / "agentprobe"
            run("go", "build", "-o", self.probe_binary, "./go/world/simlab/go2_scene/agentprobe",
                cwd=self.repo, timeout=300)

    def start(self, entity_id, input_dir=None, *, remote=False):
        if not self.active:
            raise RuntimeError("enter the AgentNodes session before starting devices")
        hostname = entity_id.lower().replace("_", "-")
        if not re.fullmatch(r"[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?", hostname):
            raise ValueError(f"invalid entity hostname: {entity_id!r}")
        mounts = ["--mount", bind_readonly(self.agent_binary, "/scene-agent")]
        remote_flags = []
        if remote:
            if entity_id != "go2":
                raise ValueError("The scene remote requires the go2 node")
            here = Path(__file__).resolve().parent
            teleop = here.parents[2] / "simulator/go2/examples/teleop"
            remote_flags = ["--publish", f"127.0.0.1::{STATUS_PORT}/tcp",
                            "--mount", bind_readonly(teleop, "/scene-teleop"),
                            "--mount", bind_readonly(here / "scene_remote.py", "/scene-remote.py")]
        if input_dir is not None:
            path = Path(input_dir).expanduser().resolve(strict=True)
            if not path.is_dir():
                raise ValueError(f"expected scene input directory: {path}")
            mounts.extend(["--mount", bind_readonly(path, "/run/wendy-sim")])
            mounts.extend(["--mount", bind_readonly(Path(__file__).resolve().with_name("agent_pose.py"),
                                                    "/scene-pose.py")])
        node = AgentNode(entity_id, hostname, self.network + "-" + hostname,
                         self.probe_binary, self.expected_digest)
        # Reserve before launching so a competing start cannot remove this node.
        with self.nodes_lock:
            if hostname in self.nodes and not self.nodes[hostname].closed:
                raise ValueError(f"duplicate entity hostname: {hostname}")
            self.nodes[hostname] = node
        try:
            caps = [flag for name in RUNTIME_CAPS for flag in ("--cap-add", name)]
            run("docker", "run", "--detach", "--init", "--name", node.container, "--hostname", hostname,
                "--network", self.network, "--publish", f"127.0.0.1::{PORT}/tcp",
                "--cgroupns=private", "--cap-drop=ALL", *caps, "--security-opt=seccomp=unconfined",
                *self.security_options, "--pids-limit", "2048",
                "--tmpfs", "/run:rw,nosuid,nodev", "--tmpfs", "/tmp:rw,nosuid,nodev",
                "--mount", "type=volume,dst=/var/lib", *mounts, *remote_flags,
                "--env", f"WENDY_AGENT_PORT={PORT}",
                "--env", "WENDY_CONTAINERD_ADDR=/run/containerd/containerd.sock",
                "--env", "WENDY_TELEMETRY_DIR=/tmp/telemetry", "--env", "WENDY_DATA_DIR=/tmp/data",
                self.image, timeout=180)
            run("docker", "exec", node.container, "timeout", "65", "sh", "-ec",
                "until test -f /run/agentvm/ready.json; do sleep .1; done", timeout=70)
            run("docker", "exec", "--detach", node.container, "/scene-agent")
            node.endpoint = run("docker", "port", node.container, PORT + "/tcp").stdout.strip()
            if not re.fullmatch(r"127\.0\.0\.1:\d+", node.endpoint):
                raise RuntimeError(f"expected loopback port for {entity_id}, got {node.endpoint!r}")
            node.readiness = node.probe()
            node.readiness["app_runtime"] = "containerd"
            if remote:
                run("docker", "exec", "--detach", "--env", "PYTHONPATH=/scene-teleop", node.container,
                    "python3", "/scene-remote.py")
                endpoint = run("docker", "port", node.container, f"{STATUS_PORT}/tcp").stdout.strip()
                if not re.fullmatch(r"127\.0\.0\.1:\d+", endpoint):
                    raise RuntimeError(f"expected a loopback observer for the Go2 remote, got {endpoint!r}")
                node.remote = RemoteReceiver(endpoint)
                url = f"http://127.0.0.1:{REMOTE_PORT}/api"
                check_remote = f"import urllib.request; urllib.request.urlopen('{url}/status', timeout=1).read()"
                run("docker", "exec", node.container, "timeout", "5", "sh", "-ec",
                    'until python3 -c "$1"; do sleep .1; done', "check-remote", check_remote)
                node.remote.status()
                node.readiness["app_remote_url"] = url
            if input_dir is not None:
                publish = ["python3", "/scene-pose.py"]
                run("docker", "exec", "--detach", node.container, *publish, "--serve-inputs")
                check_input = "import json,urllib.request; json.load(urllib.request.urlopen('" + INPUT_URL + "/observation.json',timeout=1))"
                run("docker", "exec", node.container, "timeout", "5", "sh", "-ec",
                    'until python3 -c "$1"; do sleep .1; done', "check-input", check_input)
                node.readiness["app_input_url"] = INPUT_URL
                initial = run("docker", "exec", node.container, *publish).stdout.strip()
                run("docker", "exec", "--detach", node.container, *publish, initial)
                node.readiness["pose_log_service"] = "mujoco-scene"
        except BaseException as error:
            if isinstance(error, Exception):
                output = run("docker", "logs", "--tail", "15", node.container, check=False)
                if output.stdout or output.stderr:
                    error.add_note((output.stdout + output.stderr).strip())
            node.close()
            raise
        self.stack.callback(node.close)
        return node

    def __exit__(self, *_):
        self.active = False
        self.stack.close()
