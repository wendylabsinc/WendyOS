"""An ordinary public-CLI journey against disposable production Agent processes.

No Go test server participates. The runner's managed Agent and its reset/export
PID are untouched. Each fixture Agent exits normally before its counters are
verified; all processes use the runner's exact Agent binary and source map.
"""

import argparse
import hashlib
import io
import json
import os
from pathlib import Path
import pwd
import shutil
import signal
import socket
import subprocess
import tarfile
import tempfile
import time


def require(condition, message):
    if not condition:
        raise AssertionError(message)


class Computer:
    def __init__(self, root, name, binary, address):
        self.name, self.binary, self.address = name, binary, address
        self.directory = root / name
        self.directory.mkdir(mode=0o700)
        self.environment = {k: os.environ[k] for k in ("PATH", "GOCOVERDIR") if k in os.environ}
        self.environment.update(HOME=str(self.directory), WENDY_CONFIG_DIR=str(self.directory),
                                WENDY_ANALYTICS="false", WENDY_RUN_NO_CLOUD_FALLBACK="1")
        (self.directory / "config.json").write_text('{"completionPromptDismissed":true}')
        identity = self.call("auth", "local-key", "show", device=False)
        self.fingerprint = identity["fingerprint"]
        self.public = self.directory / "public.txt"
        self.public.write_text(self.call("auth", "local-key", "show", device=False, as_json=False))

    def call(self, *args, device=True, as_json=True, refused=None, stdin=None, connection_notice=False,
             expected_stderr=""):
        command = [str(self.binary), "--json=" + str(as_json).lower()]
        if device:
            command += ["--device", self.address]
        result = subprocess.run(command + list(args), env=self.environment, input=stdin,
                                text=True, capture_output=True, timeout=20)
        output = result.stdout + result.stderr
        require("PRIVATE KEY" not in output, "private key appeared in CLI output")
        print(json.dumps({"computer": self.name, "command": list(args), "exit": result.returncode,
                          "stdout": result.stdout, "stderr": result.stderr}), flush=True)
        if refused is not None:
            require(result.returncode != 0 and refused in output,
                    f"expected functional refusal {refused!r}, got {output!r}")
            return result.stdout
        require(result.returncode == 0, f"CLI failed: {output}")
        expected = (self.address.rsplit(":", 1)[0]
                    + " is not enrolled: its identity was not verified against a saved device binding, and this connection is not encrypted.\n")
        require(result.stderr == expected_stderr or (connection_notice and result.stderr == expected),
                f"unexpected CLI stderr: {result.stderr}")
        return json.loads(result.stdout) if as_json else result.stdout


class Agent:
    def __init__(self, root, binary, receipt, containerd=None):
        self.root, self.binary, self.receipt = root, binary, receipt
        self.process, self.streams, self.records = None, [], []
        self.binary_hash = hashlib.sha256(binary.read_bytes()).hexdigest()
        self.native = Path(os.environ["GOCOVERDIR"]) if os.environ.get("GOCOVERDIR") else None
        if self.native:
            source = json.loads((Path(os.environ["WENDY_E2E_RUN_DIR"]) / "coverage/source.json").read_text())
            require(source["binaries"]["wendy-agent"]["sha256"] == self.binary_hash,
                    "fixture Agent differs from the runner's instrumented production binary")
        # The dedicated guest has no shared host resources. Hold a consecutive
        # loopback port pair while choosing it, then let only our Agent bind it.
        for _ in range(50):
            with socket.socket() as first, socket.socket() as second:
                first.bind(("127.0.0.1", 0))
                port = first.getsockname()[1]
                if port >= 65535:
                    continue
                try:
                    second.bind(("127.0.0.1", port + 1))
                except OSError:
                    continue
                self.address = f"127.0.0.1:{port}"
                break
        else:
            raise RuntimeError("no free loopback port pair")
        self.config = root / "agent-config"
        self.config.mkdir(mode=0o700)
        (self.config / "network-access").write_text("local\n")
        self.environment = {k: os.environ[k] for k in ("PATH", "GOCOVERDIR") if k in os.environ}
        self.environment.update(HOME=str(root / "agent-home"), WENDY_CONFIG_PATH=str(self.config),
                                XDG_CONFIG_HOME=str(root / "xdg-config"),
                                XDG_DATA_HOME=str(root / "xdg-data"),
                                WENDY_DATA_DIR=str(root / "episodes"),
                                WENDY_TELEMETRY_DIR=str(root / "telemetry"),
                                WENDY_AGENT_PORT=str(port),
                                WENDY_OTEL_PORT="0", WENDY_OTEL_HTTP_PORT="0",
                                WENDY_LOCAL_SOCKET="off", WENDY_COLLECT_DMESG="false",
                                WENDY_CONTAINERD_ADDR=str(root / "unused-containerd.sock"),
                                WENDY_REGISTRY_ADDR="127.0.0.1:0")
        if containerd is not None:
            self.environment["WENDY_CONTAINERD_ADDR"] = str(containerd)
            with socket.socket() as registry:
                registry.bind(("127.0.0.1", 5000))
                self.registry_port = 5000
            self.environment["WENDY_REGISTRY_ADDR"] = f"127.0.0.1:{self.registry_port}"
        Path(self.environment["HOME"]).mkdir(mode=0o700)

    def start(self):
        require(self.process is None, "previous Agent process was not reaped")
        number = len(self.records) + 1
        self.streams = [open(self.root / f"agent-{number}.{stream}.log", "w")
                        for stream in ("stdout", "stderr")]
        self.process = subprocess.Popen([str(self.binary)], env=self.environment,
                                        stdout=self.streams[0], stderr=self.streams[1])
        deadline = time.monotonic() + 15
        while time.monotonic() < deadline:
            require(self.process.poll() is None, "production Agent exited before readiness")
            try:
                with socket.create_connection(("127.0.0.1", int(self.address.rsplit(":", 1)[1])), 0.2):
                    return
            except OSError:
                time.sleep(0.05)
        raise RuntimeError("production Agent did not open its listener")

    def reap(self, restarting=False):
        if self.process is None:
            return
        process = self.process
        if not restarting and process.poll() is None:
            process.send_signal(signal.SIGTERM)
        forced = False
        try:
            status = process.wait(timeout=15)
        except subprocess.TimeoutExpired:
            forced = True
            process.kill()  # failure cleanup only; never a successful observation
            status = process.wait()
        for stream in self.streams:
            stream.close()
        self.process = None
        counters = sorted(p.name for p in self.native.glob(f"covcounters.*.{process.pid}.*")) if self.native else []
        metadata = sorted({name.split(".")[1] for name in counters})
        logs = []
        log_directory = self.receipt.parent / "fixture-agent"
        log_directory.mkdir(mode=0o700, exist_ok=True)
        for stream in ("stdout", "stderr"):
            name = f"agent-{len(self.records) + 1}.{stream}.log"
            source = self.root / name
            require("PRIVATE KEY" not in source.read_text(), "private key appeared in Agent logs")
            shutil.copyfile(source, log_directory / name)
            logs.append("fixture-agent/" + name)
        record = {"participant": "fixture-owned production Agent", "pid": process.pid,
                  "binarySHA256": self.binary_hash, "exit": status, "forcedCleanup": forced,
                  "nativeCounters": counters, "metadataHashes": metadata,
                  "logs": logs,
                  "coverageRequested": self.native is not None}
        self.records.append(record)
        self.receipt.write_text(json.dumps(self.records, indent=2) + "\n")
        print(json.dumps(record), flush=True)
        require(not forced and status == 0, "Agent did not finish its normal lifecycle")
        if self.native:
            require(counters, "production Agent exited without native counters")
            require(all((self.native / ("covmeta." + h)).is_file() for h in metadata),
                    "production Agent counters have no matching native metadata")

    def restart(self):
        self.reap(restarting=True)
        self.start()


def access(computer, shape, role="", keyless=False):
    actual = computer.call("device", "access", connection_notice=shape == "open" or (keyless and not role))
    require(actual == {"shape": shape, "yourRole": role, "keylessApps": keyless},
            f"wrong access result: {actual}")


def journey(root, agent, cli_binary):
    owner, viewer, operator, other = [Computer(root, name, cli_binary, agent.address)
                                      for name in ("owner", "viewer", "operator", "other-owner")]
    stranger = Computer(root, "stranger", cli_binary, agent.address)
    try:
        agent.start()
        access(owner, "open")
        state = agent.config / "trusted-keys.json"
        require(not state.exists(), "Open Agent unexpectedly has an access file")
        owner.call("device", "keys", "list", refused="close it first")
        owner.call("device", "access", "close", refused="pass --yes")
        require(not state.exists(), "nonterminal refusal changed Open state")
        closed = owner.call("device", "access", "close", "--yes")
        require(closed["shape"] == "closed" and closed["owner"]["fingerprint"] == owner.fingerprint,
                "closing computer was not the owner")
        agent.restart()
        access(owner, "closed", "owner")
        require(state.stat().st_mode & 0o777 == 0o600, "access file is not mode 0600")
        before = state.read_bytes()
        owner.call("device", "keys", "remove", owner.fingerprint, "--yes", refused="last owner")
        owner.call("device", "access", "close", "--yes", refused="already closed")
        require(state.read_bytes() == before, "refused operation changed the only owner")

        for computer, role in ((viewer, "viewer"), (operator, "operator"), (other, "owner")):
            added = owner.call("device", "keys", "add", str(computer.public),
                               "--role", role, "--label", computer.name)
            require(added["fingerprint"] == computer.fingerprint and added["role"] == role
                    and added["addedBy"] == owner.fingerprint, "incorrect added-key metadata")
            access(computer, "closed", role)
        listed = owner.call("device", "keys", "list")["keys"]
        owner_label = (socket.gethostname() + "/" + pwd.getpwuid(os.geteuid()).pw_name)
        owner_label = owner_label.encode()[:128].decode(errors="ignore")
        expected = {
            owner.fingerprint: ("owner", owner_label, "", True),
            viewer.fingerprint: ("viewer", viewer.name, owner.fingerprint, False),
            operator.fingerprint: ("operator", operator.name, owner.fingerprint, False),
            other.fingerprint: ("owner", other.name, owner.fingerprint, False),
        }
        require(len(listed) == 4 and {k["fingerprint"] for k in listed} == set(expected),
                "key inventory identities differ or contain duplicates")
        for row in listed:
            actual = (row["role"], row.get("label", ""), row.get("addedBy", ""),
                      row.get("thisComputer", False))
            require(actual == expected[row["fingerprint"]],
                    f"wrong inventory metadata for {row['fingerprint']}: {actual}")
        before = state.read_bytes()
        owner.call("device", "keys", "add", str(operator.public), "--role", "viewer", refused="already trusted")
        owner.call("device", "keys", "remove", stranger.fingerprint, "--yes", refused="no trusted key")
        owner.call("device", "keys", "add", str(stranger.public), "--role", "viewer",
                   "--label", "x" * 129, refused="label")
        for computer in (viewer, operator):
            computer.call("device", "keys", "list", refused="owner role")
            computer.call("device", "access", "open", "--yes", refused="owner role")
            computer.call("device", "access", "keyless", "on", refused="owner role")
        require(state.read_bytes() == before, "role or duplicate refusal changed access state")
        logs = viewer.call("device", "logs", "--no-follow", "--tail", "100", as_json=False,
                           expected_stderr="Requesting up to 100 recent log batches from the device.\n")
        require(any("key added as viewer" in line and viewer.fingerprint in line
                    for line in logs.splitlines()),
                "viewer did not replay its fresh key-add event from this Agent")

        for enabled in (True, False):
            changed = owner.call("device", "access", "keyless", "on" if enabled else "off")
            require(changed == {"keylessApps": enabled}, "wrong switch acknowledgement")
            agent.restart()
            for computer, role in ((owner, "owner"), (viewer, "viewer"), (operator, "operator"), (other, "owner")):
                access(computer, "closed", role, enabled)
            if enabled:
                access(stranger, "closed", keyless=True)
            else:
                stranger.call("device", "access", refused="does not trust this computer's key")

        owner.call("device", "keys", "remove", operator.fingerprint, "--yes")
        agent.restart()
        owner.call("device", "keys", "add", "-", "--role", "viewer", "--label", "changed-role",
                   stdin=operator.public.read_text())
        access(operator, "closed", "viewer")
        removed = other.call("device", "keys", "remove", owner.fingerprint, "--yes")
        require(removed == {"removed": owner.fingerprint}, "owner handoff removed the wrong key")
        agent.restart()
        owner.call("device", "access", refused="does not trust this computer's key")
        remaining = other.call("device", "keys", "list")["keys"]
        require(len(remaining) == 3 and owner.fingerprint not in {k["fingerprint"] for k in remaining},
                "owner handoff did not preserve the other keys")
        access(other, "closed", "owner")
        other.call("device", "access", "open", "--yes")
        agent.restart()
        access(other, "open")
        require(not state.exists(), "reopening retained the trusted list")
        replacement = Computer(root, "replacement-owner", cli_binary, agent.address)
        replacement.call("device", "access", "close", "--yes")
        agent.restart()
        access(replacement, "closed", "owner")
        require([k["fingerprint"] for k in replacement.call("device", "keys", "list")["keys"]]
                == [replacement.fingerprint], "reclosing revived old trusted keys")
        replacement.call("device", "access", "open", "--yes")
        agent.restart()
        access(replacement, "open")
        require(not state.exists(), "final Open restoration retained an access file")
        print("Verified Open → Closed, four trusted identities, owner-only management, actual keyless restarts, role change and Open restoration", flush=True)
    finally:
        # Private production processes and key files are owned by this scenario.
        # A failed assertion never leaves an Agent running; failures remain red.
        agent.reap()


def installer_validation(root, cli_binary):
    computer = Computer(root, "installer", cli_binary, "unused")
    key = computer.directory / "local-operator-key.pem"
    before = key.read_bytes()
    announced = computer.call("install", "--close", "--device-name", "auth-modes-inert",
                              "--no-wifi", "--storage", "unsupported-storage",
                              device=False, as_json=False, refused='invalid --storage "unsupported-storage"')
    require("The device will start Closed; its owner is this computer's local key "
            + computer.fingerprint + "." in announced, "installer announced a different owner")
    require(key.read_bytes() == before and key.stat().st_mode & 0o777 == 0o600,
            "installer validation replaced or exposed the local identity")
    again = computer.call("auth", "local-key", "show", device=False)
    require(again["fingerprint"] == computer.fingerprint, "installer changed the public identity")
    print("Installer refusal retained the same owner identity before model, manifest or disk selection", flush=True)


def registry_listener(agent):
    inodes = set()
    for path in Path(f"/proc/{agent.process.pid}/fd").iterdir():
        try:
            target = str(path.readlink())
        except FileNotFoundError:
            continue
        if target.startswith("socket:["):
            inodes.add(target[8:-1])
    for line in Path("/proc/net/tcp").read_text().splitlines()[1:]:
        fields = line.split()
        if fields[1] == "0100007F:1388" and fields[3] == "0A" and fields[9] in inodes:
            print(json.dumps({"registryListener": "127.0.0.1:5000", "AgentPID": agent.process.pid}), flush=True)
            return
    raise RuntimeError("registry listener does not belong to this fixture Agent")


def registry_journey(root, agent_binary, cli_binary, receipt, fixture_path, agents):
    fixture = json.loads(fixture_path.read_text())
    require(fixture.get("disposable") is True, "registry fixture must name disposable guest resources")
    address = fixture["containerdAddress"]
    require(address not in ("/run/containerd/containerd.sock", "/var/run/containerd/containerd.sock")
            and Path(address).is_socket(), "provide the explicitly provisioned private target store")
    ctr = Path(fixture["ctrBinary"])
    docker_bin = Path(fixture["dockerBinDirectory"])
    docker_config = Path(fixture["dockerConfigDirectory"])
    docker_host = fixture["dockerHost"]
    require(os.access(ctr, os.X_OK) and os.access(docker_bin / "docker", os.X_OK),
            "requested ctr/Docker binary is missing or nonexecutable")
    require(docker_host.startswith("unix://") and Path(docker_host[7:]).is_socket(),
            "registry fixture requires its explicitly provisioned private Docker socket")
    config_path = docker_config / "config.json"
    if config_path.exists():
        config = json.loads(config_path.read_text())
        require(not config.get("auths") and not config.get("credsStore") and not config.get("credHelpers"),
                "use a dedicated Docker config without registry credentials")

    def backend(*args):
        result = subprocess.run([str(ctr), "--address", address, "--namespace", "default", *args],
                                text=True, capture_output=True, timeout=20)
        require(result.returncode == 0, "owned backend request failed: " + result.stderr)
        return result.stdout

    def image_refs():
        # ctr's table includes the target descriptor digest, so preservation
        # checks detect an overwritten pre-existing ref as well as ref removal.
        return {fields[0]: fields[2] for line in backend("images", "list").splitlines()[1:]
                if len(fields := line.split()) >= 3}

    initial_images = image_refs()
    app = "e2e-auth-registry-" + root.name.rsplit("-", 1)[-1].replace("_", "-")
    keyless_app = app + "-keyless"
    owned_apps = (app, keyless_app)
    initial_containers = set(backend("containers", "list", "--quiet").splitlines())
    # Both IDs and image names must be absent before entering any block that
    # can mutate or clean them, including failures in the later inventory check.
    require(not initial_containers.intersection(owned_apps), "fixture app already exists")
    require(not any(ref.rsplit("/", 1)[-1].split(":")[0] in owned_apps for ref in initial_images),
            "fixture image already exists")
    agent = Agent(root, agent_binary, receipt, containerd=Path(address))
    agents.append(agent)  # retained even when startup/body/cleanup throws
    try:
        owner = Computer(root, "registry-owner", cli_binary, agent.address)
        operator = Computer(root, "registry-operator", cli_binary, agent.address)
        agent.start()
        owner.call("device", "access", "close", "--yes")
        agent.restart()
        access(owner, "closed", "owner")
        registry_listener(agent)
        owner.call("device", "keys", "add", str(operator.public), "--role", "operator", "--label", operator.name)
        access(operator, "closed", "operator")
        require(owner.call("device", "apps", "list") == [], "private target store already has apps")
        project = root / app
        project.mkdir()
        source = root / "fixture_main.go"
        source.write_text('package main\nimport "fmt"\nfunc main(){fmt.Println("Auth Modes registry fixture")}\n')
        build_env = {k: v for k, v in os.environ.items() if k not in ("GOCOVERDIR", "GOFLAGS")}
        build_env["CGO_ENABLED"] = "0"
        build_env["GOCACHE"] = str(Path(__file__).resolve().parents[3] / "Build/auth-modes-go-cache")
        subprocess.run(["go", "build", "-trimpath", "-o", str(project / "app"), str(source)],
                       env=build_env, check=True, timeout=60, capture_output=True)
        (project / "Dockerfile").write_text('FROM scratch\nCOPY app /app\nCOPY marker /marker\nENTRYPOINT ["/app"]\n')
        def inspect_image(app_name, version, marker):
            image = json.loads(backend("containers", "info", app_name))["Image"]
            archive = root / (app_name + "-" + version + ".oci.tar")
            backend("images", "export", str(archive), image)
            with tarfile.open(archive) as exported:
                def blob(descriptor):
                    algorithm, digest = descriptor["digest"].split(":", 1)
                    require(algorithm == "sha256", "unexpected image digest algorithm")
                    data = exported.extractfile("blobs/sha256/" + digest).read()
                    require(hashlib.sha256(data).hexdigest() == digest, "exported blob digest mismatch")
                    return data
                descriptor = json.load(exported.extractfile("index.json"))["manifests"][0]
                manifest = json.loads(blob(descriptor))
                while "manifests" in manifest:
                    candidates = [d for d in manifest["manifests"] if d.get("platform", {}).get("os") == "linux"]
                    require(len(candidates) == 1, "export must identify exactly one application platform")
                    descriptor = candidates[0]
                    manifest = json.loads(blob(descriptor))
                actual_marker = None
                actual_app = None
                app_executable = False
                for layer in manifest["layers"]:
                    with tarfile.open(fileobj=io.BytesIO(blob(layer))) as files:
                        for member in files:
                            if member.name.lstrip("./") == "marker" and member.isfile():
                                actual_marker = files.extractfile(member).read()
                            if member.name.lstrip("./") == "app" and member.isfile():
                                actual_app = files.extractfile(member).read()
                                app_executable = member.mode & 0o111 == 0o111
                require(actual_app == (project / "app").read_bytes() and app_executable,
                        "owned backend application bytes or executable mode differ")
                require(actual_marker == marker, "owned backend contains a stale or different image marker")
                print(json.dumps({"backendImage": image, "manifestDigest": descriptor["digest"],
                                  "markerSHA256": hashlib.sha256(actual_marker).hexdigest(), "version": version}), flush=True)
            return descriptor["digest"]

        previous_digest = None
        for computer, version in ((owner, "1.0.0"), (operator, "2.0.0")):
            marker = ("Auth Modes " + version + "\n").encode()
            (project / "marker").write_bytes(marker)
            (project / "wendy.json").write_text(json.dumps({"appId": app, "version": version, "platform": "linux"}))
            environment = dict(computer.environment, PATH=str(docker_bin) + ":" + computer.environment["PATH"],
                               DOCKER_HOST=docker_host, DOCKER_CONFIG=str(docker_config))
            result = subprocess.run([str(cli_binary), "--json=false", "--device", agent.address,
                                     "run", "--prefix", str(project), "--builder", "docker",
                                     "--build-type", "docker", "--dockerfile", "Dockerfile", "--no-restart",
                                     "--chunking", "off", "--skip-cloud-registration", "--deploy"],
                                    env=environment, text=True, capture_output=True, timeout=90)
            require("PRIVATE KEY" not in result.stdout + result.stderr, "private key in deployment output")
            print(json.dumps({"deploymentVersion": version, "caller": computer.name, "exit": result.returncode,
                              "stdout": result.stdout, "stderr": result.stderr}), flush=True)
            require(result.returncode == 0 and "created (not started)" in result.stdout + result.stderr,
                    "normal CLI registry deployment failed")
            inventory = computer.call("device", "apps", "list")
            require(len(inventory) == 1 and inventory[0]["name"] == app
                    and inventory[0]["version"] == version and inventory[0]["runningState"] == "STOPPED",
                    f"wrong deployed app identity, version or state: {inventory}")
            require(app not in backend("tasks", "list", "--quiet").splitlines(), "--deploy created an unexpected task")
            digest = inspect_image(app, version, marker)
            require(digest != previous_digest, "replacement image digest did not change")
            previous_digest = digest
        stranger = Computer(root, "keyless-computer", cli_binary, agent.address)
        trusted_before = owner.call("device", "keys", "list")
        owner.call("device", "access", "keyless", "on")
        agent.restart()
        access(owner, "closed", "owner", True)
        access(stranger, "closed", keyless=True)
        registry_listener(agent)
        keyless_project = root / keyless_app
        keyless_project.mkdir()
        for name in ("app", "Dockerfile"):
            shutil.copy2(project / name, keyless_project / name)
        marker = b"Auth Modes keyless-1.0.0\n"
        (keyless_project / "marker").write_bytes(marker)
        (keyless_project / "wendy.json").write_text(json.dumps({"appId": keyless_app, "version": "1.0.0", "platform": "linux"}))
        environment = dict(stranger.environment, PATH=str(docker_bin) + ":" + stranger.environment["PATH"],
                           DOCKER_HOST=docker_host, DOCKER_CONFIG=str(docker_config))
        result = subprocess.run([str(cli_binary), "--json=false", "--device", agent.address,
                                 "run", "--prefix", str(keyless_project), "--builder", "docker",
                                 "--build-type", "docker", "--dockerfile", "Dockerfile", "--no-restart",
                                 "--chunking", "off", "--skip-cloud-registration", "--deploy"],
                                env=environment, text=True, capture_output=True, timeout=90)
        require("PRIVATE KEY" not in result.stdout + result.stderr, "private key in keyless output")
        print(json.dumps({"keylessDeployment": keyless_app, "exit": result.returncode,
                          "stdout": result.stdout, "stderr": result.stderr}), flush=True)
        require(result.returncode == 0 and "created (not started)" in result.stdout + result.stderr,
                "documented keyless deployment failed")
        inventory = owner.call("device", "apps", "list")
        require({row["name"] for row in inventory} == {app, keyless_app}
                and all(row["runningState"] == "STOPPED" for row in inventory),
                "keyless deployment disturbed the control app or started a task")
        require(keyless_app not in backend("tasks", "list", "--quiet").splitlines(), "keyless --deploy created a task")
        require(owner.call("device", "keys", "list") == trusted_before, "keyless caller gained a trusted key")
        inspect_image(keyless_app, "1.0.0", marker)
        require(inspect_image(app, "2.0.0", b"Auth Modes 2.0.0\n") == previous_digest,
                "keyless deployment replaced the control image")
        owner.call("device", "apps", "remove", keyless_app, "--force", "--cleanup")
        owner.call("device", "access", "keyless", "off")
        agent.restart()
        access(owner, "closed", "owner")
        stranger.call("device", "apps", "list", refused="does not trust this computer's key")
        operator.call("device", "apps", "remove", app, "--force", "--cleanup")
        require(owner.call("device", "apps", "list") == [], "owned app was not removed")
        owner.call("device", "access", "open", "--yes")
        agent.restart()
        access(owner, "open")
        require(not (agent.config / "trusted-keys.json").exists(), "registry fixture did not restore Open")
        print("Production CLI registry deploy/update and exact app removal verified; no app was started", flush=True)
    finally:
        try:
            # Both exact app names were absent initially. No task is ever started;
            # clean partial imports/containers without touching pre-existing refs.
            for owned_app in owned_apps:
                if owned_app in backend("containers", "list", "--quiet").splitlines():
                    require(owned_app not in backend("tasks", "list", "--quiet").splitlines(),
                            "unexpected task retained for explicit guest cleanup")
                    backend("containers", "delete", owned_app)
            current = set(backend("images", "list", "--quiet").splitlines())
            for ref in sorted(current - initial_images.keys()):
                require(ref.rsplit("/", 1)[-1].split(":")[0] in owned_apps,
                        "unattributed image retained for guest cleanup")
                backend("images", "remove", ref)
            require(image_refs() == initial_images,
                    "registry cleanup changed pre-existing image refs or content")
        finally:
            agent.reap()


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("--agent", type=Path)
    parser.add_argument("--cli", type=Path, required=True)
    parser.add_argument("--artifacts", type=Path, required=True)
    parser.add_argument("--installer-validation", action="store_true")
    parser.add_argument("--registry-fixture", type=Path)
    args = parser.parse_args()
    receipt_root = args.artifacts.resolve()
    receipt_root.mkdir(parents=True, exist_ok=True)
    if os.environ.get("GOCOVERDIR"):
        require(receipt_root == Path(os.environ["GOCOVERDIR"]).resolve().parent.parent,
                "artifact and native coverage test identities differ")
    receipt = receipt_root / "auth-modes-agent-processes.json"
    directory, fixture, agents = None, None, []

    def interrupted(_signal, _frame):
        raise InterruptedError("scenario interrupted; cleaning up its private Agent")

    signal.signal(signal.SIGTERM, interrupted)
    try:
        with tempfile.TemporaryDirectory(prefix="auth-modes-agent-", dir="/tmp" if args.registry_fixture else Path.cwd()) as directory:
            try:
                if args.installer_validation:
                    installer_validation(Path(directory), args.cli.resolve())
                else:
                    require(args.agent is not None, "provide the production Agent binary")
                    require(os.environ.get("WENDY_E2E_AUTH_MODES_DISPOSABLE_AGENT") == "true",
                            "production Agent lifecycle requires an explicitly disposable guest")
                    if args.registry_fixture:
                        fixture = registry_journey(Path(directory), args.agent.resolve(), args.cli.resolve(),
                                                   receipt, args.registry_fixture, agents)
                    else:
                        fixture = Agent(Path(directory), args.agent.resolve(), receipt)
                        agents.append(fixture)
                        journey(Path(directory), fixture, args.cli.resolve())
            finally:
                for created in agents:
                    if created.process is not None:
                        created.reap()
    finally:
        records = [record for created in agents for record in created.records]
        if agents:
            receipt.write_text(json.dumps(records, indent=2) + "\n")
        cleanup = {"temporaryRootRemoved": directory is not None and not Path(directory).exists(),
                   "allAgentsReaped": all(created.process is None for created in agents),
                   "AgentProcessCount": len(records)}
        (receipt_root / "auth-modes-agent-cleanup.json").write_text(json.dumps(cleanup, indent=2) + "\n")
        print(json.dumps({"cleanup": cleanup}), flush=True)
        require(cleanup["temporaryRootRemoved"] and cleanup["allAgentsReaped"], "private fixture cleanup incomplete")
