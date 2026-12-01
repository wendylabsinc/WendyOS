"""An ordinary public-CLI journey against disposable production Agent processes.

No Go test server participates. The runner's managed Agent and its reset/export
PID are untouched. Each fixture Agent exits normally before its counters are
verified; all processes use the runner's exact Agent binary and source map.
"""

import argparse
import datetime
import hashlib
import io
import json
import os
from pathlib import Path
import pwd
import pty
import re
import select
import fcntl
import struct
import termios
import selectors
import shutil
import signal
import socket
import subprocess
import tarfile
import tempfile
import time
import urllib.request


def require(condition, message):
    if not condition:
        raise AssertionError(message)


class Computer:
    def __init__(self, root, name, binary, address, prefix=()):
        self.prefix = list(prefix)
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

    def call(self, *args, device=True, as_json=True, refused=None, refused_exit=None, stdin=None, connection_notice=False,
             expected_stderr=""):
        command = self.prefix + [str(self.binary), "--json=" + str(as_json).lower()]
        if device:
            command += ["--device", self.address]
        result = subprocess.run(command + list(args), env=self.environment, input=stdin,
                                text=True, capture_output=True, timeout=20)
        output = result.stdout + result.stderr
        require("PRIVATE KEY" not in output, "private key appeared in CLI output")
        print(json.dumps({"computer": self.name, "command": list(args), "exit": result.returncode,
                          "stdout": result.stdout, "stderr": result.stderr}), flush=True)
        if refused is not None:
            require(result.returncode != 0 and (refused_exit is None or result.returncode == refused_exit)
                    and refused in output,
                    f"expected functional refusal {refused!r}, got {output!r}")
            return output
        require(result.returncode == 0, f"CLI failed: {output}")
        expected = (self.address.rsplit(":", 1)[0]
                    + " is not enrolled: its identity was not verified against a saved device binding, and this connection is not encrypted.\n")
        require(result.stderr == expected_stderr or (connection_notice and result.stderr == expected),
                f"unexpected CLI stderr: {result.stderr}")
        return json.loads(result.stdout) if as_json else result.stdout


class Agent:
    def __init__(self, root, binary, receipt, containerd=None, namespace=None):
        self.root, self.binary, self.receipt = root, binary, receipt
        self.process, self.streams, self.records = None, [], []
        self.namespace, self.pid = namespace, None
        self.prefix = namespace["agentPrefix"] if namespace else []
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
        if namespace:
            self.address = f"{namespace['agentIP']}:{port}"
        self.config = root / "agent-config"
        self.config.mkdir(mode=0o700)
        (self.config / "network-access").write_text("network\n" if namespace else "local\n")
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
        if namespace:
            self.environment["WENDY_LOCAL_SOCKET"] = "on"
            self.environment["WENDY_AGENT_SUPERVISOR"] = "1"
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
        self.process = subprocess.Popen(self.prefix + [str(self.binary)], env=self.environment,
                                        stdout=self.streams[0], stderr=self.streams[1])
        ready_port = int(self.address.rsplit(":", 1)[1])
        provisioning = self.config / "provisioning.json"
        if provisioning.exists() and json.loads(provisioning.read_text()).get("enrolled"):
            ready_port += 1
        deadline = time.monotonic() + 15
        while time.monotonic() < deadline:
            require(self.process.poll() is None, "production Agent exited before readiness")
            if self.namespace:
                # Namespace entry may have a monitor. Identify the actual
                # production executable among its descendants, never count the
                # launcher's PID as an Agent export.
                pending = [self.process.pid]
                while pending:
                    candidate = pending.pop()
                    proc = Path(f"/proc/{candidate}")
                    try:
                        pending += [int(v) for v in (proc / f"task/{candidate}/children").read_text().split()]
                    except (FileNotFoundError, PermissionError):
                        pass
                    try:
                        if (proc / "exe").resolve() == self.binary:
                            require((proc / "status").read_text().split("Uid:", 1)[1].split()[0] == str(os.getuid()),
                                    "namespace Agent did not run as the ordinary user")
                            require(str((proc / "ns/net").readlink()) == self.namespace["agentNetworkNamespace"],
                                    "production Agent left its provisioned network namespace")
                            self.pid = candidate
                            break
                    except (FileNotFoundError, PermissionError):
                        pass
                if self.pid:
                    probe = subprocess.run(self.namespace["clientPrefix"] + ["python3", "-c",
                        "import socket; socket.create_connection((" + repr(self.namespace["agentIP"]) + "," + str(ready_port) + "), .2).close()"],
                        env={"PATH": self.environment["PATH"]}, capture_output=True, timeout=3)
                    if probe.returncode == 0:
                        print(json.dumps({"namespaceAgentPID": self.pid, "launcherPID": self.process.pid,
                                          "networkNamespace": str(Path(f"/proc/{self.pid}/ns/net").readlink())}), flush=True)
                        return
                time.sleep(0.05)
            else:
                self.pid = self.process.pid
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
            os.kill(self.pid or process.pid, signal.SIGTERM)
        forced = False
        try:
            status = process.wait(timeout=15)
        except subprocess.TimeoutExpired:
            forced = True
            os.kill(self.pid or process.pid, signal.SIGKILL)  # failure cleanup only
            status = process.wait(timeout=15)
        for stream in self.streams:
            stream.close()
        self.process = None
        counters = sorted(p.name for p in self.native.glob(f"covcounters.*.{self.pid}.*")) if self.native else []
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
        record = {"participant": "fixture-owned production Agent", "pid": self.pid,
                  "launcherPID": process.pid,
                  "binarySHA256": self.binary_hash, "exit": status, "forcedCleanup": forced,
                  "nativeCounters": counters, "metadataHashes": metadata,
                  "logs": logs,
                  "coverageRequested": self.native is not None}
        self.records.append(record)
        self.receipt.write_text(json.dumps(self.records, indent=2) + "\n")
        self.pid = None
        print(json.dumps(record), flush=True)
        require(not forced and status == 0, "Agent did not finish its normal lifecycle")
        if self.native:
            require(counters, "production Agent exited without native counters")
            require(all((self.native / ("covmeta." + h)).is_file() for h in metadata),
                    "production Agent counters have no matching native metadata")

    def restart(self):
        self.reap(restarting=True)
        self.start()


def access(computer, shape, role="", keyless=False, display=False, first_contact=False):
    notice = ("First contact with " + computer.address.rsplit(":", 1)[0]
              + ": its identity was not verified against a saved device binding.\n") if first_contact else ""
    actual = computer.call("device", "access", connection_notice=shape == "open" or (keyless and not role),
                           expected_stderr=notice)
    require(actual == {"shape": shape, "yourRole": role, "keylessApps": keyless},
            f"wrong access result: {actual}")
    if display:
        text = computer.call("device", "access", as_json=False,
                             connection_notice=shape == "open" or (keyless and not role))
        expected = "Access: " + shape.title() + "\n"
        if shape == "closed":
            expected += "Keyless apps: " + ("on" if keyless else "off") + "\nYour role: " + (role or "none (connected without a key)") + "\n"
        require(text == expected, "human access output differs from the observed state")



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
            if computer is viewer:
                missing = computer.public.with_name("pubilc.txt")
                require(not missing.exists(), "mistyped teammate export path unexpectedly exists")
                prior = owner.call("device", "keys", "list")
                unchanged = state.read_bytes()
                refused = owner.call("device", "keys", "add", str(missing), "--role", role,
                                     refused="reading public key:")
                require(json.loads(refused)["error"]["message"]
                        == f"reading public key: open {missing}: no such file or directory"
                        and state.read_bytes() == unchanged
                        and sorted(owner.call("device", "keys", "list")["keys"], key=lambda row: row["fingerprint"])
                        == sorted(prior["keys"], key=lambda row: row["fingerprint"]),
                        "mistyped public export changed inventory or lost its exact local-file diagnostic")
                # Retry the same teammate's actual exported public key below.
            added = owner.call("device", "keys", "add", str(computer.public),
                               "--role", role, "--label", computer.name)
            require(added["fingerprint"] == computer.fingerprint and added["role"] == role
                    and added["addedBy"] == owner.fingerprint, "incorrect added-key metadata")
            access(computer, "closed", role, display=True)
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
        capabilities = owner.call("device", "build-host", "status")
        marker = agent.config / "build-host-enabled"
        require(not capabilities["builder_enabled"] and not marker.exists(), "builder role was unexpectedly enabled")
        diagnostic = "Build host enabled. Target it with wendy run --build-host <device>.\n"
        if not capabilities["buildkit_available"]:
            diagnostic += ("Note: This device has no BuildKit daemon yet, so builds sent here will be refused.\n"
                           "      Install buildkitd and start it on unix:///run/buildkit/buildkitd.sock before targeting this host.\n")
        owner.call("device", "build-host", "enable", as_json=False, expected_stderr=diagnostic)
        require(marker.is_file() and marker.stat().st_mode & 0o777 == 0o600,
                "builder role opt-in marker is missing or exposed")
        require(owner.call("device", "build-host", "status")["builder_enabled"], "builder role did not enable")
        operator.call("device", "build-host", "disable", refused="owner role")
        require(marker.is_file() and marker.stat().st_mode & 0o777 == 0o600
                and owner.call("device", "build-host", "status")["builder_enabled"],
                "operator denial changed the builder role or its marker")
        owner.call("device", "build-host", "disable", as_json=False,
                   expected_stderr="Build host disabled. This device will refuse remote builds.\n")
        require(not owner.call("device", "build-host", "status")["builder_enabled"] and not marker.exists(),
                "builder role did not disable")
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
        unsupported = credential_fixtures(root, "TestAuthModesPublicKeyFixtures")
        for name in ("P256", "MLDSA44"):
            owner.call("device", "keys", "add", str(unsupported / (name + ".pem")),
                       "--role", "viewer", refused="trusted keys must be ML-DSA-65")
            require(state.read_bytes() == before and owner.call("device", "keys", "list")["keys"] == listed,
                    "unsupported public algorithm changed the trusted identities or metadata")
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
                access(stranger, "closed", keyless=True, display=True)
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


def protective_closed_start(agent, computer):
    pid = agent.pid
    computer.call("device", "apps", "list", refused="does not trust this computer's key")
    log = (agent.root / f"agent-{len(agent.records) + 1}.stderr.log").read_text()
    require(agent.process.poll() is None and agent.pid == pid
            and "device access file is unusable" in log and "Closed with no trusted key" in log,
            "unusable saved state did not retain the same live protective Closed PID")
    print(json.dumps({"protectiveClosedPID":pid,"sameLivePID":True}), flush=True)
    return log


def recover_store_journey(root, agent, cli_binary):
    """A29: offline accidental truncation, then restore this fixture's own backup."""
    owner = Computer(root, "recovery-owner", cli_binary, agent.address)
    operator = Computer(root, "recovery-operator", cli_binary, agent.address)
    try:
        agent.start()
        owner.call("device", "access", "close", "--yes")
        agent.restart()
        owner.call("device", "keys", "add", str(operator.public), "--role", "operator", "--label", operator.name)
        state = agent.config / "trusted-keys.json"
        before = state.read_bytes()
        inventory = owner.call("device", "keys", "list")
        backup = root / "trusted-keys.backup.json"
        backup.write_bytes(before)
        backup.chmod(0o600)
        agent.reap()
        incompatible = json.loads(before)
        incompatible["keys"][1]["role"] = "retired-role"
        for label, data, mode, diagnostic in (
            ("truncated", before[:len(before) // 2], 0o600, "parsing trusted keys"),
            ("group writable", before, 0o660, "writable by group or others"),
            ("incompatible saved role", json.dumps(incompatible).encode(), 0o600, "unknown role"),
        ):
            state.write_bytes(data)  # passive saved state while the Agent is stopped
            state.chmod(mode)
            agent.start()
            log = protective_closed_start(agent, owner)
            require(diagnostic in log and state.read_bytes() == data
                    and state.stat().st_mode & 0o777 == mode, "saved-state refusal changed its retained input")
            print(json.dumps({"savedStateCase":label,"retainedBytesSHA256":hashlib.sha256(data).hexdigest(),
                              "retainedMode":oct(mode)}), flush=True)
            agent.reap()
        state.write_bytes(backup.read_bytes())
        state.chmod(0o600)
        agent.start()
        access(owner, "closed", "owner", display=True)
        access(operator, "closed", "operator", display=True)
        require(state.read_bytes() == before and owner.call("device", "keys", "list") == inventory,
                "valid backup did not recover the same identities and metadata")
        permissions = agent.config.stat().st_mode & 0o777
        pid = agent.pid
        try:
            agent.config.chmod(0o500)
            for command, diagnostic in (
                (("access", "keyless", "on"), "writing trusted keys:"),
                (("access", "open", "--yes"), "removing " + str(state) + ":"),
            ):
                refused = owner.call("device", *command, refused=diagnostic)
                require("permission denied" in refused and state.read_bytes() == before
                        and owner.call("device", "keys", "list") == inventory,
                        "persistence refusal changed owners or lost its precise storage error")
                access(owner, "closed", "owner")
                require(agent.process.poll() is None and agent.pid == pid,
                        "failed persistence restarted the live Closed Agent")
        finally:
            agent.config.chmod(permissions)
        owner.call("device", "access", "keyless", "on")
        agent.restart()
        access(owner, "closed", "owner", keyless=True)
        owner.call("device", "access", "keyless", "off")
        agent.restart()
        access(owner, "closed", "owner")
        owner.call("device", "access", "open", "--yes")
        agent.restart()
        access(owner, "open", display=True)
        require(not state.exists(), "recovered owner could not restore Open")
        print("A29 restored its own valid backup after unusable saved states; no identity was replaced", flush=True)
    finally:
        agent.reap()


def seed_journey(root, agent, cli_binary):
    """A30: supported config-partition handoff on an explicitly disposable guest."""
    partition = Path("/config")
    require(partition.is_dir() and not partition.is_symlink() and os.access(partition, os.W_OK),
            "A30 requires an externally provisioned writable /config in the disposable guest")
    require(not list(partition.iterdir()), "A30 requires an empty, exclusively owned config partition")
    seed_path = partition / "trusted-keys.json"
    owner = Computer(root, "seed-owner", cli_binary, agent.address)
    operator = Computer(root, "seed-operator", cli_binary, agent.address)
    identity = owner.call("auth", "local-key", "show", device=False)
    seed = json.dumps({"shape": "closed", "keyless_apps": False, "keys": [{
        "public_key": identity["publicKey"], "role": "owner", "label": "A30 installer",
        "added_at": datetime.datetime.now(datetime.timezone.utc).isoformat(), "added_by": "install"}]}).encode()
    unusable_seed = seed[:len(seed) // 2]
    try:
        seed_path.write_bytes(unusable_seed)
        agent.start()
        protective_closed_start(agent, owner)
        require(seed_path.read_bytes() == unusable_seed
                and not (agent.config / "trusted-keys.json").exists()
                and not (agent.config / "trusted-keys.seed-applied").exists(),
                "unusable install seed was removed, installed or marked consumed")
        agent.reap()
        # Restore this fixture's own valid owner handoff while stopped.
        seed_path.write_bytes(seed)
        agent.start()
        access(owner, "closed", "owner")
        state = agent.config / "trusted-keys.json"
        applied = agent.config / "trusted-keys.seed-applied"
        require(state.read_bytes() == seed and state.stat().st_mode & 0o777 == 0o600,
                "installed seed bytes or access mode differ")
        require(applied.read_text() == hashlib.sha256(seed).hexdigest()
                and applied.stat().st_mode & 0o777 == 0o600 and not seed_path.exists(),
                "seed consumption receipt, mode or source removal differ")
        keys = owner.call("device", "keys", "list")["keys"]
        require(len(keys) == 1 and keys[0]["fingerprint"] == owner.fingerprint
                and keys[0]["role"] == "owner" and keys[0]["addedBy"] == "install"
                and keys[0]["label"] == "A30 installer" and keys[0]["thisComputer"],
                "seeded owner's public inventory differs")
        agent.reap()
        agent.start()
        access(owner, "closed", "owner")
        require(state.read_bytes() == seed and not seed_path.exists(), "cold start changed seeded ownership")
        owner.call("device", "keys", "add", str(operator.public), "--role", "operator", "--label", "A30 operator")
        persisted = state.read_bytes()
        agent.reap()
        # A later installation's pending handoff uses the same legitimate
        # owner, with updated descriptive metadata; durable owners still win.
        pending = seed.replace(b"A30 installer", b"A30 pending install")
        seed_path.write_bytes(pending)
        agent.start()
        access(operator, "closed", "operator")
        require(state.read_bytes() == persisted and not seed_path.exists(),
                "pending installation replaced ordinary post-install role changes")
        owner.call("device", "access", "open", "--yes")
        agent.restart()
        access(owner, "open")
        agent.reap()
        seed_path.write_bytes(seed)
        agent.start()
        access(owner, "open")
        require(not seed_path.exists() and not state.exists() and applied.read_text() == hashlib.sha256(seed).hexdigest(),
                "a consumed seed reclosed the reopened device")
        print("A30 consumed the install seed once, persisted owner/operator changes, and retained Open after cold start", flush=True)
    finally:
        try:
            agent.reap()
        finally:
            # The empty-partition preflight precedes this guard. Delete only the
            # exact seed created here; never sweep another config-partition file.
            if seed_path.exists():
                require(seed_path.read_bytes() in (unusable_seed, seed, seed.replace(b"A30 installer", b"A30 pending install")),
                        "changed seed retained for guest recovery")
                seed_path.unlink()
            require(not list(partition.iterdir()), "unexpected config-partition content retained")

def namespace_fixture(path):
    fixture = json.loads(path.read_text())
    require(fixture.get("disposable") is True, "private namespace fixture must be explicitly disposable")
    probes = {}
    for name in ("agentPrefix", "clientPrefix"):
        prefix = fixture[name]
        require(isinstance(prefix, list) and prefix and all(isinstance(v, str) for v in prefix)
                and Path(prefix[0]).is_absolute() and os.access(prefix[0], os.X_OK),
                "provide the externally provisioned namespace exec prefix")
        result = subprocess.run(prefix + ["python3", "-c",
            "import os,json;print(json.dumps({'uid':os.getuid(),'net':os.readlink('/proc/self/ns/net'),'mount':os.readlink('/proc/self/ns/mnt')}))"],
            capture_output=True, text=True, timeout=5)
        require(result.returncode == 0 and not result.stderr, "namespace executor preflight failed")
        probes[name] = json.loads(result.stdout)
        require(probes[name]["uid"] == os.getuid(), "namespace command did not run as the ordinary guest user")
    require(probes["agentPrefix"]["net"] != probes["clientPrefix"]["net"]
            and all(p["net"] != os.readlink("/proc/self/ns/net") for p in probes.values()),
            "Agent/client must use distinct provisioned namespaces outside the runner namespace")
    require(probes["agentPrefix"]["mount"] != os.readlink("/proc/self/ns/mnt"),
            "private Agent mount view must differ from the runner")
    fixture["agentNetworkNamespace"] = probes["agentPrefix"]["net"]
    print(json.dumps({"namespacePreflight": probes}), flush=True)
    return fixture


def namespace_files(fixture, script):
    result = subprocess.run(fixture["agentPrefix"] + ["python3", "-c", script],
                            capture_output=True, text=True, timeout=5)
    require(result.returncode == 0 and not result.stderr, "private namespace file observation failed: " + result.stderr)
    return json.loads(result.stdout)


def namespace_avahi(fixture):
    return namespace_files(fixture, "import json,xml.etree.ElementTree as E;r=E.parse('/etc/avahi/services/wendy-agent.service').getroot();s=next(x for x in r.findall('service') if x.findtext('type')=='_wendyos._udp');print(json.dumps({'port':int(s.findtext('port')),'txt':dict((x.text or '').split('=',1) for x in s.findall('txt-record') if '=' in (x.text or ''))}))")


def namespace_cleanup(fixture, pids):
    cleanup = "import pathlib,json,stat;owned=" + repr({str(pid) for pid in pids}) + ";removed=[]\n"
    cleanup += "for name in ['remote-seen.lan','cloud-enrolled']:\n p=pathlib.Path('/run/wendy-agent')/name\n if p.exists():\n  assert p.read_text().strip() in owned,'foreign PID marker retained';p.unlink();removed.append(str(p))\n"
    cleanup += "for name in ['/var/lib/wendy/agent-control/agent.sock','/var/lib/wendy/sensor-read/sensors.sock']:\n p=pathlib.Path(name)\n if p.exists():\n  assert stat.S_ISSOCK(p.stat().st_mode),'foreign node retained';p.unlink();removed.append(name)\nprint(json.dumps(removed))"
    if fixture.get("avahiInode") is not None:
        cleanup += "\np=pathlib.Path('/etc/avahi/services/wendy-agent.service');assert not p.is_symlink();assert (p.stat().st_dev,p.stat().st_ino)==" + repr(tuple(fixture["avahiInode"])) + ";p.unlink()\n"
        # Print only once after the final cleanup operation.
        cleanup = cleanup.replace("print(json.dumps(removed))", "") + "print(json.dumps(removed))"
    return namespace_files(fixture, cleanup)


def warm_discovery_marker(table, service, address):
    name = re.compile(r"(?<![\w.-])" + re.escape(service) + r"(?![\w.-])")
    ip = re.compile(r"(?<![\d.])" + re.escape(address) + r"(?![\d.])")
    rows = [line for line in table.splitlines() if name.search(line) and ip.search(line)]
    require(len(rows) == 1, "warm discovery omitted or duplicated the exact target")
    require(not re.search(r"warning|error|failed|timed out|panic:", table, re.IGNORECASE),
            "warm discovery contains an unrelated diagnostic")
    legends = [line.strip() for line in table.splitlines() if line.strip().startswith("● provisioned")]
    if ("◐" in rows[0] and "○" not in rows[0] and "●" not in rows[0]
            and legends == ["● provisioned  ○ unprovisioned  ◐ closed (trusted keys only)"]):
        return "WARM_DISCOVERY_CLOSED_CONTRACT_PASSED"
    require("○" in rows[0] and "◐" not in rows[0] and "●" not in rows[0]
            and "◐ closed (trusted keys only)" not in table
            and legends == ["● provisioned  ○ unprovisioned"],
            "warm discovery failed differently from WDY-4450")
    return "AUTH_MODES_WARM_DISCOVERY_LOST_CLOSED"


def namespace_journey(root, agent, cli_binary, fixture):
    observed = namespace_files(fixture, "import pathlib,json; paths=['/var/lib/wendy/agent-control/agent.sock','/var/lib/wendy/sensor-read/sensors.sock','/run/wendy-agent/remote-seen.lan'];print(json.dumps({p:pathlib.Path(p).exists() for p in paths}))")
    require(not any(observed.values()), "private namespace already has a socket or remote marker")
    owner = Computer(root, "lan-owner", cli_binary, agent.address, fixture["clientPrefix"])
    viewer = Computer(root, "lan-viewer", cli_binary, agent.address, fixture["clientPrefix"])
    local = Computer(root, "socket-operator", cli_binary, agent.address, fixture["agentPrefix"])
    local.environment["WENDY_AGENT_SOCKET"] = "/var/lib/wendy/agent-control/agent.sock"
    publisher = None
    publisher_receipt = {"started": False, "reaped": False, "forcedCleanup": False}
    try:
        agent.start()
        owner.call("device", "access", "close", "--yes")
        agent.restart()
        access(owner, "closed", "owner", display=True)
        owner.call("device", "keys", "add", str(viewer.public), "--role", "viewer", "--label", viewer.name)
        agent.reap()
        agent.start()
        # Only public GetAccess has been used since cold start. The UDS
        # represents the documented local operator, and must not count as LAN.
        access(local, "closed", "operator", display=True)
        facts = namespace_files(fixture, "import os,json,pathlib,stat;p=pathlib.Path('/run/wendy-agent/remote-seen.lan');s=pathlib.Path('/var/lib/wendy/agent-control/agent.sock');print(json.dumps({'marker':p.read_text() if p.exists() else '', 'socket':stat.S_ISSOCK(s.stat().st_mode),'mode':oct(s.stat().st_mode&0o777)}))")
        require(facts["socket"] and facts["mode"] == "0o660" and facts["marker"].strip() != str(agent.pid),
                "local socket mode or non-LAN accounting differs")
        access(viewer, "closed", "viewer", display=True)
        viewer.call("device", "info")
        marker = namespace_files(fixture, "import pathlib,json;print(json.dumps(pathlib.Path('/run/wendy-agent/remote-seen.lan').read_text()))")
        require(marker.strip() == str(agent.pid), "remote contact marker is not this actual Agent PID")
        logs = viewer.call("device", "logs", "--no-follow", "--tail", "100", as_json=False,
                           expected_stderr="Requesting up to 100 recent log batches from the device.\n")
        require(any(viewer.fingerprint in line and "key added as viewer" in line for line in logs.splitlines()),
                "authenticated LAN viewer did not replay its fresh event")
        xml = namespace_avahi(fixture)
        require(xml["txt"].get("access") == "closed" and xml["txt"].get("tls") == "false"
                and xml["port"] == int(agent.address.rsplit(":", 1)[1]),
                "actual Agent-authored advertisement disagrees with its observed Closed listener")
        service = "AuthModes-" + root.name.rsplit("-", 1)[-1]
        publisher_source = """import json,os,signal,socket,sys,time
from zeroconf import Zeroconf,ServiceInfo
name,ip,port,txt=sys.argv[1:];properties=json.loads(txt);properties["displayname"]=name;z=Zeroconf(interfaces=[ip]);s=ServiceInfo('_wendyos._udp.local.',name+'._wendyos._udp.local.',addresses=[socket.inet_aton(ip)],port=int(port),properties=properties,server=name.lower()+'.local.')
def stop(a,b):raise KeyboardInterrupt
signal.signal(signal.SIGTERM,stop)
try:
 z.register_service(s);print(json.dumps({'ready':True,'pid':os.getpid(),'group':os.getpgrp()}),flush=True)
 sys.stdin.readline()
except KeyboardInterrupt:pass
finally:z.unregister_service(s);z.close()
"""
        publisher = subprocess.Popen(fixture["agentPrefix"] + ["/usr/bin/env", "PYTHONPATH=" + fixture["publisherPythonPath"],
            "/usr/bin/python3", "-u", "-c", publisher_source,
            service, fixture["agentIP"], str(xml["port"]), json.dumps(xml["txt"])],
            env={"PATH": os.environ["PATH"]},
            stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, start_new_session=True)
        publisher_receipt.update(started=True, launcherPID=publisher.pid)
        with selectors.DefaultSelector() as ready:
            ready.register(publisher.stdout, selectors.EVENT_READ)
            require(ready.select(8), "private mDNS publisher not ready")
            announcement = json.loads(publisher.stdout.readline())
            require(announcement.get("ready") is True and announcement.get("group") == publisher.pid,
                    "private mDNS publisher did not register in its owned process group")
            publisher_receipt["publisherPID"] = announcement["pid"]
        # Discovery is read-only. Allow bounded multicast convergence, retrying
        # only an empty target observation, never a command/setup failure.
        for _ in range(3):
            discovered = viewer.call("discover", "--type", "lan", "--timeout", "5s", device=False)
            targets = [row for row in discovered["lanDevices"] if row["displayName"] == service]
            if targets:
                break
        require(len(targets) == 1 and targets[0]["ipAddress"] == fixture["agentIP"]
                and targets[0].get("access") == "closed", "JSON discovery omitted the selected Closed target")
        # A separately fresh computer proves initial human discovery. Cached
        # rediscovery is a distinct contract; do not infer it from this table.
        browser = Computer(root, "lan-discovery", cli_binary, agent.address, fixture["clientPrefix"])
        owner.call("device", "keys", "add", str(browser.public), "--role", "viewer", "--label", browser.name)
        status, table = terminal_call(browser, ["discover", "--type", "lan", "--timeout", "5s"],
                                      r"Scanning for WendyOS devices|Closed", b"", device=False)
        require(status == 0 and any(service in row and fixture["agentIP"] in row and "◐" in row
                                    for row in table.splitlines())
                and "◐ closed (trusted keys only)" in table,
                "public discovery omitted declared target, address or exact Closed glyph/legend")
        access(browser, "closed", "viewer")
        unchanged = (agent.config / "trusted-keys.json").read_bytes()
        status, warm = terminal_call(browser, ["discover", "--type", "lan", "--timeout", "5s"],
                                     r"Scanning for WendyOS devices|AuthModes", b"", device=False)
        require(status == 0, "warm discovery command failed")
        access(browser, "closed", "viewer")
        require((agent.config / "trusted-keys.json").read_bytes() == unchanged
                and namespace_avahi(fixture) == xml, "rediscovery changed the authoritative Closed state")
        print(warm_discovery_marker(warm, service, fixture["agentIP"]), flush=True)
        print(json.dumps({"declaredAdvertisement":service,"AgentPID":agent.pid,"markerPID":int(marker),
                          "AgentAuthoredAccessTXT":xml["txt"]["access"],"AgentAuthoredPort":xml["port"],
                          "publicationInstanceDeclared":True,"authenticatedViewer":viewer.fingerprint}), flush=True)
        owner.call("device", "access", "open", "--yes")
        agent.restart()
        access(owner, "open", display=True)
        print("Private LAN discovery, local socket operator status and authenticated viewer contact verified", flush=True)
    finally:
        try:
            if publisher is not None:
                try:
                    stdout, stderr = publisher.communicate(input="stop\n", timeout=8)
                except subprocess.TimeoutExpired:
                    publisher_receipt["forcedCleanup"] = True
                    # The externally provisioned prefix can contain sudo monitors.
                    # Signal all ordinary-user descendants in this owned session;
                    # their launchers then exit and are reaped by communicate.
                    for sig in (signal.SIGTERM, signal.SIGKILL):
                        cleanup = ("import os,signal;\ntry:os.killpg(" + str(publisher.pid)
                                   + "," + str(int(sig)) + ")\nexcept ProcessLookupError:pass\nexcept PermissionError:pass")
                        result = subprocess.run(fixture["agentPrefix"] + ["/usr/bin/python3", "-c", cleanup],
                                                capture_output=True, text=True, timeout=5)
                        require(result.returncode == 0 and not result.stderr, "publisher cleanup command failed")
                        try:
                            stdout, stderr = publisher.communicate(timeout=5)
                            break
                        except subprocess.TimeoutExpired:
                            if sig == signal.SIGKILL:
                                raise
                finally:
                    publisher_receipt.update(reaped=publisher.poll() is not None, exit=publisher.returncode)
                    scan = ("import pathlib,json;found=[]\nfor p in pathlib.Path('/proc').iterdir():\n"
                            " if p.name.isdigit():\n  try:\n   fields=(p/'stat').read_text().rsplit(')',1)[1].split()\n"
                            "   if int(fields[2])==" + str(publisher.pid) + ":found.append(int(p.name))\n"
                            "  except (FileNotFoundError,ProcessLookupError,PermissionError):pass\nprint(json.dumps(found))")
                    publisher_receipt["remainingGroupPIDs"] = namespace_files(fixture, scan)
                    (agent.receipt.parent / "auth-modes-mdns-cleanup.json").write_text(
                        json.dumps(publisher_receipt, indent=2) + "\n")
                    print(json.dumps({"publisherCleanup":publisher_receipt}), flush=True)
                require(publisher.returncode == 0 and not stderr and not publisher_receipt["forcedCleanup"]
                        and not publisher_receipt["remainingGroupPIDs"],
                        "mDNS publisher did not stop normally: " + stderr)
        finally:
            agent.reap()


def credential_fixtures(root, test_name):
    repo = Path(__file__).resolve().parents[3]
    setup = root / "credential-fixture"
    setup.mkdir(mode=0o700)
    overlay = root / "credential-overlay.json"
    overlay.write_text(json.dumps({"Replace": {
        str(repo / "go/internal/cli/commands/auth_modes_offline_fixture_test.go"):
        str(Path(__file__).with_name("offline_enrolled_test.go"))}}))
    environment = {k: v for k, v in os.environ.items() if k not in ("GOCOVERDIR", "GOFLAGS")}
    environment.update(WENDY_AUTH_MODES_OFFLINE_FIXTURE=str(setup),
                       GOCACHE=str(repo / "Build/auth-modes-go-cache"),
                       GOMODCACHE=os.environ.get("GOMODCACHE", str(Path(pwd.getpwuid(os.getuid()).pw_dir) / "go/pkg/mod")))
    generated = subprocess.run(["go", "test", "-overlay", str(overlay), "-count=1",
                               "-run", "^" + test_name + "$", "./internal/cli/commands"],
                              cwd=repo / "go", env=environment, capture_output=True, text=True, timeout=120)
    require(generated.returncode == 0, "first-party credential fixture setup failed: " + generated.stderr)
    return setup


def offline_enrolled_journey(root, agent, cli_binary, fixture):
    setup = credential_fixtures(root, "TestAuthModesOfflineCredentialFixture")
    print(json.dumps({"offlinePKISetup": "first-party deliverypki; uninstrumented", "liveCloudIssuance": False}), flush=True)
    operator = Computer(root, "offline-operator", cli_binary, agent.address, fixture["clientPrefix"])
    shutil.copyfile(setup / "operator.json", operator.directory / "config.json")
    (operator.directory / "config.json").chmod(0o600)
    for name in ("provisioning.json", "device-key.pem"):
        shutil.copyfile(setup / name, agent.config / name)
        (agent.config / name).chmod(0o600)
    identity = operator.call("auth", "local-key", "show", device=False)
    dormant = json.dumps({"shape": "closed", "keyless_apps": True, "keys": [{
        "public_key": identity["publicKey"], "role": "owner", "label": "offline dormant owner",
        "added_at": datetime.datetime.now(datetime.timezone.utc).isoformat(), "added_by": "install"}]}).encode()
    state = agent.config / "trusted-keys.json"
    state.write_bytes(dormant)
    state.chmod(0o600)
    before = {name: (agent.config / name).read_bytes()
              for name in ("provisioning.json", "device-key.pem", "trusted-keys.json")}
    try:
        agent.start()
        access(operator, "enrolled", display=True, first_contact=True)
        public_identity = json.loads((setup / "target-public.json").read_text())
        expected_principal = public_identity["principal"]
        binding = json.loads((operator.directory / "config.json").read_text())["devicePins"][fixture["agentIP"]]
        require(binding == {"orgId": 0, "cloudGRPC": "cloud.invalid:443", "assetId": expected_principal.rsplit("/", 1)[1],
                            "principal": expected_principal, "source": "lan"},
                "normal first contact did not save the exact fixture tenant/device binding")
        known_devices = json.loads((operator.directory / "known_devices.json").read_text())
        saved_identity = known_devices[expected_principal]
        require(saved_identity["spkiFingerprint"] == public_identity["spkiFingerprint"]
                and saved_identity["notAfter"] == public_identity["notAfter"],
                "saved SPKI or expiry differs from the actual fixture certificate")
        local_only = Computer(root, "local-key-only", cli_binary, agent.address, fixture["clientPrefix"])
        local_key = local_only.directory / "local-operator-key.pem"
        unchanged_key = local_key.read_bytes()
        refusal = json.loads(local_only.call("device", "info", refused_exit=3,
            refused="Run 'wendy auth login' for the device's organization"))["error"]
        require(refusal["code"] == "device_auth_required" and refusal["exit"] == 3 and refusal["retryable"] is False
                and refusal["message"] == ('device "' + fixture["agentIP"]
                    + '" is enrolled in Wendy Cloud and only accepts operator certificates of its organization; '
                    + "local keys are not used while a device is enrolled. Run 'wendy auth login' for the device's organization."),
                "signed-out Enrolled guidance has the wrong structured code, retry policy or message")
        require(local_key.read_bytes() == unchanged_key, "sign-in guidance replaced the local identity")
        require(operator.call("device", "info")["version"], "authorized tenant operator lost ordinary info access")
        require(json.loads((operator.directory / "config.json").read_text())["devicePins"][fixture["agentIP"]] == binding,
                "unrelated sign-in refusal changed the authorized operator binding")
        xml = namespace_avahi(fixture)
        expected_principal = json.loads(before["provisioning.json"])["principalURI"]
        require(xml["txt"].get("access") == "enrolled" and xml["txt"].get("principal") == expected_principal
                and xml["txt"].get("tls") == "true" and xml["port"] == int(agent.address.rsplit(":", 1)[1]) + 1,
                "offline Agent-authored Enrolled advertisement differs from persisted identity")
        for command in (("access", "close", "--yes"), ("access", "open", "--yes"),
                        ("access", "keyless", "off"), ("keys", "list"),
                        ("keys", "add", str(operator.public), "--role", "viewer"),
                        ("keys", "remove", operator.fingerprint, "--yes")):
            operator.call("device", *command, refused="Wendy Cloud manages who may use it")
            require(all((agent.config / name).read_bytes() == value for name, value in before.items()),
                    "Enrolled refusal changed dormant keys or enrollment state")
            require(json.loads((operator.directory / "config.json").read_text())["devicePins"][fixture["agentIP"]] == binding,
                    "Cloud-managed refusal changed the saved device binding")
        agent.reap()
        unusable = dormant[:len(dormant) // 2]
        state.write_bytes(unusable)  # offline fixture state; enrollment itself is intact
        agent.start()
        pid = agent.pid
        access(operator, "enrolled", display=True)
        require(operator.call("device", "info")["version"] and agent.process.poll() is None and agent.pid == pid,
                "unusable dormant state interrupted the same live Enrolled Agent")
        operator.call("device", "keys", "list", refused="Wendy Cloud manages who may use it")
        require(state.read_bytes() == unusable
                and all((agent.config / name).read_bytes() == before[name]
                        for name in ("provisioning.json", "device-key.pem")),
                "Enrolled startup changed its retained dormant bytes or legitimate identity")
        agent.reap()
        state.write_bytes(dormant)
        agent.start()
        access(operator, "enrolled", display=True)
        require(state.read_bytes() == dormant, "offline valid backup did not restore dormant Closed state")
        print("Offline Enrolled startup and six Cloud-managed refusals preserve the legitimate isolated tenant and dormant keys", flush=True)
    finally:
        agent.reap()


def terminal_call(computer, args, prompt, answer, device=True, target=None):
    command = computer.prefix + [str(computer.binary), "--json=false"]
    if device:
        command += ["--device", computer.address]
    command += list(args)
    pid, fd = pty.fork()
    if pid == 0:
        os.execvpe(command[0], command, dict(computer.environment, TERM="xterm-256color"))
    transcript, answered, status = bytearray(), False, None
    navigation_offset = None
    fcntl.ioctl(fd, termios.TIOCSWINSZ, struct.pack("HHHH", 45, 140, 0, 0))
    deadline = time.monotonic() + 30
    try:
        while status is None:
            require(time.monotonic() < deadline, "bounded terminal fixture did not finish")
            if select.select([fd], [], [], 0.05)[0]:
                try:
                    data = os.read(fd, 65536)
                except OSError:
                    data = b""
                transcript += data
                require(len(transcript) <= 2 * 1024 * 1024, "unexpectedly large terminal transcript")
                if not answered and navigation_offset is None and re.search(prompt, transcript.decode(errors="replace")):
                    os.write(fd, answer)
                    if target is None:
                        answered = True
                    else:
                        navigation_offset = len(transcript)
                elif navigation_offset is not None and not answered:
                    fresh = re.sub(r"\x1b\[[0-?]*[ -/]*[@-~]", "", transcript[navigation_offset:].decode(errors="replace"))
                    if target in fresh:
                        os.write(fd, b"\r")
                        answered = True
            child, observed = os.waitpid(pid, os.WNOHANG)
            if child:
                status = os.waitstatus_to_exitcode(observed)
        require(answered, "expected terminal choice/consent was not observed")
        text = transcript.decode(errors="replace")
        require("PRIVATE KEY" not in text, "private key in terminal output")
        print(json.dumps({"terminalCommand":args,"exit":status,"transcript":text}), flush=True)
        return status, re.sub(r"\x1b\[[0-?]*[ -/]*[@-~]", "", text).replace("\r", "")
    finally:
        if status is None:
            os.kill(pid, signal.SIGTERM)
            until = time.monotonic() + 5
            while True:
                child, _ = os.waitpid(pid, os.WNOHANG)
                if child:
                    break
                if time.monotonic() >= until:
                    os.kill(pid, signal.SIGKILL)
                    os.waitpid(pid, 0)
                    break
                time.sleep(0.05)
        os.close(fd)


def interactive_journey(root, agent, cli_binary):
    owner = Computer(root, "interactive-owner", cli_binary, agent.address)
    key = owner.directory / "local-operator-key.pem"
    before = key.read_bytes()
    for label, machine, selection in (("Linux Desktop", "Linux machine", b"\x1b[F"),
                                      ("Headless Mac", "Mac", b"\t")):
        for close in (False, True):
            args = ["install", "--device-name", "auth-modes-inert", "--no-wifi", "--pre-enroll=false"]
            if close:
                args.append("--close")
            status, text = terminal_call(owner, args, "Select a device", selection, device=False, target=label)
            require(label in text, "terminal picker did not show the intended desktop")
            if close:
                require(status != 0 and ("--close is not supported for " + machine + " installs") in text
                        and "install without --close, then run 'wendy device access close'" in text,
                        "interactive desktop close did not provide its actionable refusal")
            else:
                require(status == 0 and ("Install wendy-agent on your " + machine + ":") in text,
                        "desktop instructions do not name the selected machine")
                command = "curl -fsSL https://install.wendy.dev/agent.sh | bash"
                if machine == "Linux machine":
                    require(command + " -s -- --network-access network" in text,
                            "Linux instructions omitted explicit network access")
                else:
                    require(command in text and "--network-access network" not in text
                            and "When Wendy Agent first opens, choose Allow Other Devices" in text
                            and "Allow Access from Other Devices" in text,
                            "Mac instructions omitted first-launch network consent")
            require(key.read_bytes() == before and key.stat().st_mode & 0o777 == 0o600,
                    "desktop choice changed the original local identity")
    try:
        agent.start()
        access(owner, "open")
        status, text = terminal_call(owner, ["device", "access", "close"], r"\[y/N\]|\(y/n\)", b"y\r")
        require(status == 0 and "Closed. This computer's key" in text and owner.fingerprint in text,
                "explicit terminal Yes did not close with the original owner")
        agent.restart()
        access(owner, "closed", "owner", display=True)
        status, text = terminal_call(owner, ["device", "access", "open"], r"\[y/N\]|\(y/n\)", b"y\r")
        require(status == 0 and "Open. Every key was dropped" in text, "explicit terminal Yes did not reopen")
        agent.restart()
        access(owner, "open", display=True)
        require(not (agent.config / "trusted-keys.json").exists() and key.read_bytes() == before,
                "interactive restoration retained keys or changed the computer identity")
        print("Interactive desktop previews/refusals and explicit owner consent verified without an image write", flush=True)
    finally:
        agent.reap()


def sudo_identity_journey(cli_binary, receipt_root, fixture_path):
    fixture = json.loads(fixture_path.read_text())
    require(fixture.get("disposable") is True and os.getuid() != 0,
            "A01 requires the externally provisioned disposable home fixture and ordinary caller")
    homes = [(fixture["invokingHome"], fixture["privateUserSource"]),
             (fixture["rootHome"], fixture["privateRootSource"])]
    require(all(Path(home).is_absolute() for home, _ in homes) and homes[1][0] == "/root"
            and homes[0][0] == pwd.getpwuid(os.getuid()).pw_dir and homes[0][0] != homes[1][0],
            "A01 requires distinct absolute private homes")
    environment = {k: os.environ[k] for k in ("PATH", "GOCOVERDIR") if k in os.environ}
    environment["HOME"] = homes[0][0]
    guard = "import os,pathlib,json,hashlib,socket\nhomes=" + repr(homes) + "\n"
    guard += "mounts={}\nfor line in pathlib.Path('/proc/self/mountinfo').read_text().splitlines():\n f=line.split();i=f.index('-');mounts[f[4]]=(f[i+1],f[i+2])\n"
    guard += "for home,source in homes:assert mounts.get(home)==('tmpfs',source),'home is not the provisioned private tmpfs'\n"
    guard += "assert [n for _,n in socket.if_nameindex()]==['lo'],'private home namespace has a network interface'\n"

    def execute(prefix, command, cover=None):
        require(isinstance(prefix, list) and prefix and Path(prefix[0]).is_absolute(), "invalid external A01 prefix")
        result = subprocess.run(prefix + command, env=dict(environment, **({"GOCOVERDIR":str(cover)} if cover else {})), cwd="/tmp",
                                capture_output=True, text=True, timeout=20)
        require("PRIVATE KEY" not in result.stdout + result.stderr, "private key in A01 recorder output")
        return result

    def inspect(prefix):
        script = guard + "files={};dirs={};unexpected=[]\n"
        script += "for home,_ in homes:\n if os.getuid()!=0 and home==homes[1][0]:continue\n d=pathlib.Path(home)/'.wendy';dirs[str(d)]=d.exists()\n if d.exists():\n  assert not d.is_symlink()\n  for p in d.iterdir():\n   if p.name not in ['local-operator-key.pem','config.json'] or p.is_symlink() or not p.is_file():unexpected.append(str(p));continue\n   st=p.stat();files[str(p)]={'sha256':hashlib.sha256(p.read_bytes()).hexdigest(),'uid':st.st_uid,'mode':st.st_mode&0o777}\n"
        script += "print(json.dumps(dict(files=files,dirs=dirs,unexpected=unexpected,uid=os.getuid(),home=os.environ.get('HOME'),sudoUID=os.environ.get('SUDO_UID'),configDir=os.environ.get('WENDY_CONFIG_DIR'),mount=os.readlink('/proc/self/ns/mnt'),binarySHA256=hashlib.sha256(pathlib.Path(" + repr(str(cli_binary)) + ").read_bytes()).hexdigest())))"
        result = execute(prefix, ["/usr/bin/python3", "-c", script])
        require(result.returncode == 0 and not result.stderr, "A01 namespace inspection failed: " + result.stderr)
        return json.loads(result.stdout)

    ordinary, elevated = fixture["ordinaryPrefix"], fixture["elevatedPrefix"]
    regular, initial = inspect(ordinary), inspect(elevated)
    expected_binary = hashlib.sha256(cli_binary.read_bytes()).hexdigest()
    require(regular["uid"] == os.getuid() and regular["home"] == homes[0][0]
            and initial["uid"] == 0 and initial["home"] == homes[1][0]
            and int(initial["sudoUID"]) == os.getuid() and not initial["configDir"] and not regular["configDir"]
            and regular["mount"] == initial["mount"] != os.readlink('/proc/self/ns/mnt')
            and regular["binarySHA256"] == initial["binarySHA256"] == expected_binary
            and not initial["files"] and not initial["unexpected"], "A01 private-home or actual sudo preflight differs")
    observations = []
    native = Path(os.environ["GOCOVERDIR"]).resolve() if os.environ.get("GOCOVERDIR") else None
    if native:
        require(native.parent.parent == receipt_root.resolve() and native.stat().st_uid == os.getuid(),
                "A01 native handoff requires this run's exact caller-owned coverage directory")

    def native_snapshot(folder):
        files = {}
        for path in folder.iterdir():
            st = path.lstat()
            require(path.is_file() and not path.is_symlink(), "non-regular native artifact retained")
            files[path.name] = dict(device=st.st_dev, inode=st.st_ino, uid=st.st_uid, gid=st.st_gid,
                                    mode=st.st_mode & 0o777, size=st.st_size,
                                    sha256=hashlib.sha256(path.read_bytes()).hexdigest())
        return files

    def hand_back_invocation(folder, before):
        directory = folder.stat()
        require(folder.parent == receipt_root,
                "A01 staging escaped this test's artifact directory")
        script = guard + r'''
import re,stat,sys
folder=pathlib.Path(sys.argv[1]);uid,gid=map(int,sys.argv[2:4]);identity=json.loads(sys.argv[4])
s=folder.lstat();assert stat.S_ISDIR(s.st_mode) and s.st_uid==uid and s.st_mode&0o777==0o700 and [s.st_dev,s.st_ino]==identity
fd=os.open(folder,os.O_RDONLY|os.O_DIRECTORY|os.O_NOFOLLOW)
def info(p):
 s=p.lstat();assert stat.S_ISREG(s.st_mode)
 return dict(device=s.st_dev,inode=s.st_ino,uid=s.st_uid,gid=s.st_gid,mode=s.st_mode&0o777,size=s.st_size,sha256=hashlib.sha256(p.read_bytes()).hexdigest())
new={p.name:info(p) for p in folder.iterdir()}
receipts=[(name,re.fullmatch(r'invocation\.(\d+)\.\d+',name)) for name in new if name.startswith('invocation.')]
assert len(receipts)==1 and receipts[0][1] and new[receipts[0][0]]['size']==0,'expected one actual invocation PID'
pid=int(receipts[0][1][1]);assert not pathlib.Path('/proc',str(pid)).exists(),'actual CLI has not exited'
counters=[(name,re.fullmatch(r'covcounters\.([0-9a-f]{32})\.(\d+)\.\d+',name)) for name in new if name.startswith('covcounters.')]
assert all(m and int(m[2])==pid for _,m in counters),'native counters do not match this invocation PID'
hashes={m[1] for _,m in counters};allowed={receipts[0][0]}|{name for name,_ in counters}|{'covmeta.'+h for h in hashes}
error=None if counters else 'actual CLI exited with an invocation receipt but no counters'
# Even an interrupted invocation keeps its exact readable receipt as failing evidence.
selected=set(new) if counters else {receipts[0][0]}
assert (not counters or set(new)<=allowed) and all(new[name]['uid']==0 for name in selected),'unattributed native artifact'
for name in selected:
 record=new[name];child=os.open(name,os.O_RDONLY|os.O_NOFOLLOW,dir_fd=fd)
 try:
  s=os.fstat(child);assert stat.S_ISREG(s.st_mode) and (s.st_dev,s.st_ino)==(record['device'],record['inode'])
  os.fchown(child,uid,gid);os.fchmod(child,0o600)
 finally:os.close(child)
os.close(fd)
print(json.dumps(dict(pid=pid,beforeFiles={},newFiles=new,handedBack=sorted(selected),coverageError=error)))
'''
        result = execute(elevated, ["/usr/bin/python3", "-c", script, str(folder), str(os.getuid()),
            str(os.getgid()), json.dumps([directory.st_dev, directory.st_ino])])
        require(result.returncode == 0 and not result.stderr, "A01 per-invocation handoff failed: " + result.stderr)
        transfer = json.loads(result.stdout)
        transferred, deduplicated = [], []
        for name in transfer["handedBack"]:
            source = folder / name
            st = source.lstat()
            require(source.is_file() and not source.is_symlink() and st.st_uid == os.getuid()
                    and st.st_mode & 0o777 == 0o600
                    and hashlib.sha256(source.read_bytes()).hexdigest() == transfer["newFiles"][name]["sha256"],
                    "ordinary UID cannot read/hash the handed-back native file")
            destination = native / name
            if destination.exists():
                require(name.startswith("covmeta.") and destination.is_file() and not destination.is_symlink()
                        and destination.stat().st_uid == os.getuid()
                        and destination.read_bytes() == source.read_bytes(), "native metadata deduplication differs")
                deduplicated.append(name)
            else:
                os.link(source, destination)  # atomic no-overwrite import, preserving the ordinary owner
                transferred.append(name)
            source.unlink()
        after = native_snapshot(native)
        require(all(after[name] == record for name, record in before.items())
                and set(after) == set(before) | set(transferred), "import replaced an existing capture or its owner")
        transfer.update(beforeScenarioFiles=before, afterFiles=after, imported=transferred,
                        deduplicatedMetadata=deduplicated, ordinaryUIDReadAndHashVerified=True)
        return transfer

    def call(prefix, *arguments, success=True, refusal=None):
        previous = native_snapshot(native) if native else None
        transfer, result = None, None
        command = ["/usr/bin/env", "WENDY_ANALYTICS=false", str(cli_binary), *arguments]
        try:
            if native and prefix == elevated:
                with tempfile.TemporaryDirectory(prefix="sudo-native-", dir=receipt_root) as temporary:
                    folder = Path(temporary)
                    require(not list(folder.iterdir()), "A01 requires a fresh per-invocation capture")
                    try:
                        result = execute(prefix, command, cover=folder)
                    finally:
                        transfer = hand_back_invocation(folder, previous)
            else:
                result = execute(prefix, command)
                if native:
                    after = native_snapshot(native)
                    new = {name:record for name,record in after.items() if name not in previous}
                    receipts = [re.fullmatch(r"invocation\.(\d+)\.\d+", name) for name in new if name.startswith("invocation.")]
                    require(len(receipts) == 1 and receipts[0], "ordinary CLI has no unique invocation PID")
                    pid = int(receipts[0][1])
                    counters = [re.fullmatch(r"covcounters\.([0-9a-f]{32})\.(\d+)\.\d+", name)
                                for name in new if name.startswith("covcounters.")]
                    require(counters and all(m and int(m[2]) == pid for m in counters)
                            and all(record["uid"] == os.getuid() for record in after.values()),
                            "ordinary CLI counters or ownership differ")
                    transfer = dict(pid=pid,beforeFiles=previous,afterFiles=after,handedBack=[],coverageError=None,
                                    ordinaryUIDReadAndHashVerified=True)
        finally:
            observations.append({"command":list(arguments),"elevated":prefix == elevated,
                                 "exit":result.returncode if result else None,"nativeHandoff":transfer})
        require(not transfer or transfer["coverageError"] is None, "actual CLI emitted incomplete native coverage")
        require((result.returncode == 0 and not result.stderr) if success else
                (result.returncode != 0 and refusal in result.stdout + result.stderr),
                "A01 public CLI result differs: " + result.stdout + result.stderr)
        return result.stdout + result.stderr

    key = str(Path(homes[0][0]) / ".wendy/local-operator-key.pem")
    root_key = str(Path(homes[1][0]) / ".wendy/local-operator-key.pem")
    try:
        call(elevated, "--json", "auth", "local-key", "show", success=False, refusal="run wendy without sudo")
        install = ["--json=false", "install", "--close", "--device-name", "auth-modes-sudo",
                   "--no-wifi", "--storage", "unsupported-storage"]
        call(elevated, *install, success=False, refusal="--close needs this computer's local key")
        require(not inspect(elevated)["files"], "sudo created an identity or config before the user")
        identity = json.loads(call(ordinary, "--json", "auth", "local-key", "show"))
        original = inspect(elevated)["files"]
        require(identity["path"] == key and original[key]["uid"] == os.getuid()
                and original[key]["mode"] == 0o600 and root_key not in original,
                "ordinary CLI did not create its own private invoking-user identity")
        under_sudo = json.loads(call(elevated, "--json", "auth", "local-key", "show"))
        require(under_sudo == identity, "sudo reported a different public identity or key path")
        announced = call(elevated, *install, success=False, refusal='invalid --storage "unsupported-storage"')
        require("The device will start Closed; its owner is this computer's local key "
                + identity["fingerprint"] + "." in announced, "sudo installer announced a different owner")
        after = inspect(elevated)
        require(after["files"].get(key) == original[key] and root_key not in after["files"]
                and not after["unexpected"], "sudo replaced the bytes, owner or mode, or created a root key")
        print("A01 true sudo refused creation and preserved the invoking user's exact 0600 identity", flush=True)
    finally:
        current = inspect(elevated)
        cleanup = guard + "expected=" + repr(current["files"]) + "\n"
        cleanup += "for name,record in expected.items():\n p=pathlib.Path(name);assert not p.is_symlink() and p.is_file();assert hashlib.sha256(p.read_bytes()).hexdigest()==record['sha256'];p.unlink()\n"
        cleanup += "for name,existed in " + repr(initial["dirs"]) + ".items():\n p=pathlib.Path(name)\n if not existed and p.exists() and not list(p.iterdir()):p.rmdir()\n"
        result = execute(elevated, ["/usr/bin/python3", "-c", cleanup])
        clean = inspect(elevated)
        receipt = {"binarySHA256":expected_binary,"commands":observations,"privateHomeSourcesVerified":True,
                   "cleanedFiles":sorted(current["files"]),"noIdentityOrConfigRemains":not clean["files"],
                   "unexpectedArtifacts":clean["unexpected"]}
        (receipt_root / "auth-modes-sudo-identity.json").write_text(json.dumps(receipt,indent=2)+"\n")
        require(result.returncode == 0 and not result.stderr and not clean["files"] and not clean["unexpected"],
                "A01 exact private artifact cleanup failed")


def legacy_journey(root, current_agent, cli_binary, receipt_root, fixture_path):
    fixture = json.loads(fixture_path.read_text())
    binary = Path(fixture["binary"]).resolve()
    require(fixture.get("disposable") is True and os.access(binary, os.X_OK),
            "legacy compatibility requires its explicitly provisioned executable")
    digest = hashlib.sha256(binary.read_bytes()).hexdigest()
    require(digest == fixture["sha256"], "legacy fixture executable digest changed")
    # Reuse supported path/port isolation, not the current Agent's capture
    # identity. No current Agent is started by this compatibility fixture.
    spec = Agent(root, current_agent, receipt_root / "unused-current-agent.json")
    require(digest != spec.binary_hash, "legacy fixture must be the separate pre-feature binary")
    environment = dict(spec.environment)
    environment.pop("GOCOVERDIR", None)
    computer = Computer(root, "legacy-reader", cli_binary, spec.address)
    key = computer.directory / "local-operator-key.pem"
    before = key.read_bytes()
    streams = [open(root / ("legacy." + stream + ".log"), "w") for stream in ("stdout", "stderr")]
    process, forced = None, False
    try:
        process = subprocess.Popen([str(binary)], env=environment, stdout=streams[0], stderr=streams[1])
        deadline = time.monotonic() + 30
        while True:
            require(process.poll() is None, "legacy fixture exited before listener readiness")
            try:
                with socket.create_connection(("127.0.0.1", int(spec.address.rsplit(":", 1)[1])), 0.2):
                    break
            except OSError:
                require(time.monotonic() < deadline, "legacy fixture did not open its listener")
                time.sleep(0.05)
        info = computer.call("device", "info", connection_notice=True)
        require(info["version"] and info["os"], "legacy read-only info did not report a real Agent")
        for command in (("access",), ("keys", "list")):
            computer.call("device", *command,
                          refused="this device's agent does not support access shapes; update it with 'wendy device update'")
        require(key.read_bytes() == before, "legacy compatibility refusal changed the local identity")
        print("Legacy Agent read-only info succeeds; public access/key commands retain actionable unsupported-shape refusals", flush=True)
    finally:
        records = []
        if process is not None:
            if process.poll() is None:
                process.terminate()
            try:
                status = process.wait(timeout=15)
            except subprocess.TimeoutExpired:
                forced = True
                process.kill()
                status = process.wait(timeout=5)
            records.append({"participant":"legacy pre-feature Agent (uninstrumented)", "pid":process.pid,
                            "binarySHA256":digest,"exit":status,"forcedCleanup":forced,"reaped":True,
                            "coverageRequested":False,"nativeCounters":[]})
        for stream in streams:
            stream.close()
        (receipt_root / "auth-modes-legacy-agent-processes.json").write_text(json.dumps(records,indent=2)+"\n")
        require(records and not forced and records[0]["exit"] == 0, "legacy fixture did not finish normally")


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
    for model in ("linux-desktop", "unitree-g1"):
        plan = computer.call("install", "plan", "--device-type", model, device=False)
        require(plan["device_type"] == model and plan["method"] == "agent"
                and not plan.get("command") and not plan.get("artifact_url"),
                "agent-only preview requested image installation")
        require("No OS image write" in plan["erase_scope"] and plan["requirements"],
                "preview omitted its non-flash scope or requirements")
    if os.environ.get("WENDY_E2E_AUTH_MODES_INSTALLER_CATALOG") == "true":
        destination = root / "absent-pi-target"
        require(not destination.exists(), "Pi refusal destination already exists")
        try:
            shown = computer.call("install", "--close", "--device-type", "raspberry-pi-5",
                                  "--device-name", "auth-modes-pi-refusal", "--no-wifi", "--drive", str(destination),
                                  device=False, as_json=False, refused="--close is not supported when writing a drive")
            require(computer.fingerprint in shown, "Pi refusal announced a different owner")
        finally:
            require(not destination.exists() and key.read_bytes() == before,
                    "Pi refusal touched its absent destination or changed the owner identity")
    computer.call("device", "access", "keyless", "perhaps", device=False,
                  refused="want on or off")
    print("Installer refusal retained the same owner identity before model, manifest or disk selection", flush=True)


def desktop_close_validation(root, cli_binary):
    computer = Computer(root, "desktop-installer", cli_binary, "unused")
    key = computer.directory / "local-operator-key.pem"
    before = key.read_bytes()
    wrong_routes = []
    for model, label in (("linux-desktop", "Linux machine"), ("headless-mac", "Mac")):
        command = [str(cli_binary), "--json=false", "install", "--close", "--device-name",
                   "auth-modes-inert", "--no-wifi", "--device-type", model]
        result = subprocess.run(command, env=computer.environment, text=True, capture_output=True, timeout=20)
        require("PRIVATE KEY" not in result.stdout + result.stderr, "private key in installer output")
        require(key.read_bytes() == before, "desktop route changed the local identity")
        print(json.dumps({"desktopRoute": model, "exit": result.returncode,
                          "stdout": result.stdout, "stderr": result.stderr}), flush=True)
        seed_output = ("The device will start Closed; its owner is this computer's local key "
                       + computer.fingerprint + ".\n")
        refusal = ("✗ --close is not supported for " + label + " installs: they write no config partition; "
                   "install without --close, then run 'wendy device access close'\n")
        correct = result.returncode == 2 and result.stdout in ("", seed_output) and result.stderr == refusal
        expected_output = seed_output + "Fetching available devices...\n"
        known = (result.returncode == 1 and result.stdout == expected_output
                 and result.stderr.startswith('✗ device type "' + model + '" not found in manifest; available: ')
                 and len(result.stderr.splitlines()) == 1
                 and "warning" not in result.stderr.lower() and "could not fetch" not in result.stderr.lower())
        require(correct or known, "unexpected desktop setup/tool/functional failure")
        wrong_routes.append(not correct)
    require(all(wrong_routes) or not any(wrong_routes), "desktop aliases have mixed correct and known outcomes")
    print("AUTH_MODES_DESKTOP_MANIFEST_ROUTE" if any(wrong_routes) else "DESKTOP_CLOSE_CONTRACT_PASSED", flush=True)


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
    app = "e2e-auth-registry-" + hashlib.sha256(root.name.encode()).hexdigest()[:16]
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
        lifecycle = os.environ.get("WENDY_E2E_AUTH_MODES_APP_LIFECYCLE") == "true"
        if lifecycle:
            with socket.socket() as probe:
                probe.bind(("127.0.0.1", 0))
                app_port = probe.getsockname()[1]
            source.write_text(r'''package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"sync/atomic"
	"time"
)

func main() {
	marker, err := os.ReadFile("/marker")
	if err != nil {
		panic(err)
	}
	if len(os.Args) == 2 && os.Args[1] == "--marker" {
		fmt.Print(string(marker))
		return
	}
	token := make([]byte, 16)
	if _, err := rand.Read(token); err != nil {
		panic(err)
	}
	instance := hex.EncodeToString(token)
	fmt.Printf("Auth Modes instance %s %s", instance, marker)
	stdinMode := len(os.Args) == 2 && os.Args[1] == "--stdin-echo"
	var input atomic.Value
	input.Store("")
	server := &http.Server{Addr: "127.0.0.1:PORT"}
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%sinstance:%s\n", marker, instance)
		if stdinMode {
			fmt.Fprintf(w, "input:%s\n", input.Load().(string))
		}
	})
	if !stdinMode {
		panic(server.ListenAndServe())
	}
	go func() {
		if err := server.ListenAndServe(); err != http.ErrServerClosed {
			panic(err)
		}
	}()
	scanner := bufio.NewScanner(os.Stdin)
	if !scanner.Scan() {
		panic("expected ordinary stdin value")
	}
	input.Store(scanner.Text())
	fmt.Printf("Auth Modes accepted input %s\n", scanner.Text())
	if !scanner.Scan() || scanner.Text() != "quit" {
		panic("expected ordinary quit")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := server.Shutdown(ctx); err != nil {
		panic(err)
	}
	fmt.Println("Auth Modes stdin complete")
}
'''.replace("PORT", str(app_port)))
        else:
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

        def deployment(computer, directory, chunking, *mode):
            environment = dict(computer.environment, PATH=str(docker_bin) + ":" + computer.environment["PATH"],
                               DOCKER_HOST=docker_host, DOCKER_CONFIG=str(docker_config))
            command = [str(cli_binary), "--json=false", "--device", agent.address,
                       "run", "--prefix", str(directory), "--builder", "docker", "--build-type", "docker",
                       "--dockerfile", "Dockerfile", "--no-restart", "--chunking", chunking,
                       "--skip-cloud-registration", *mode]
            return command, environment

        previous_digest = None
        deployments = [(owner, "1.0.0", "off"), (operator, "2.0.0", "off")]
        if lifecycle:
            deployments.append((operator, "3.0.0", "force"))
        for computer, version, chunking in deployments:
            marker = ("Auth Modes " + version + "\n").encode()
            (project / "marker").write_bytes(marker)
            config = {"appId": app, "version": version, "platform": "linux"}
            if lifecycle:
                config["entitlements"] = [{"type": "network", "mode": "host"}]
            (project / "wendy.json").write_text(json.dumps(config))
            mode = ["--deploy"] if chunking == "off" else ["--user-args=--marker"]
            command, environment = deployment(computer, project, chunking, *mode)
            result = subprocess.run(command, env=environment, text=True, capture_output=True, timeout=90)
            require("PRIVATE KEY" not in result.stdout + result.stderr, "private key in deployment output")
            print(json.dumps({"deploymentVersion": version, "caller": computer.name, "exit": result.returncode,
                              "stdout": result.stdout, "stderr": result.stderr}), flush=True)
            expected_output = "created (not started)" if chunking == "off" else marker.decode()
            require(result.returncode == 0 and expected_output in (result.stdout + result.stderr).replace("\r\n", "\n"),
                    "normal CLI image delivery or its stopped/one-shot runtime proof failed")
            inventory = computer.call("device", "apps", "list")
            require(len(inventory) == 1 and inventory[0]["name"] == app
                    and inventory[0]["version"] == version and inventory[0]["runningState"] == "STOPPED",
                    f"wrong deployed app identity, version or state: {inventory}")
            if chunking == "off":
                require(app not in backend("tasks", "list", "--quiet").splitlines(), "--deploy created an unexpected task")
            else:
                require(not any(line.split()[0] == app and line.split()[-1] == "RUNNING"
                                for line in backend("tasks", "list").splitlines()[1:]),
                        "one-shot chunked app remained running")
            digest = inspect_image(app, version, marker)
            require(digest != previous_digest, "replacement image digest did not change")
            previous_digest = digest
            control_version, control_marker = version, marker
            if lifecycle and chunking == "off":
                viewer = Computer(root, "app-viewer-" + version, cli_binary, agent.address)
                owner.call("device", "keys", "add", str(viewer.public), "--role", "viewer", "--label", viewer.name)
                access(viewer, "closed", "viewer")
                viewer.call("device", "apps", "start", app, "--detach", refused="needs the operator role")
                require(app not in backend("tasks", "list", "--quiet").splitlines(), "viewer started the stopped app")
                instances = []
                for _ in range(2):
                    started = operator.call("device", "apps", "start", app, "--detach")
                    require(started["status"] == "started", "detached start claimed unexpected readiness")
                    deadline = time.monotonic() + 15
                    while True:
                        try:
                            with urllib.request.urlopen(f"http://127.0.0.1:{app_port}/", timeout=1) as response:
                                payload = response.read()
                            break
                        except OSError:
                            require(time.monotonic() < deadline, "owned application never became reachable")
                            time.sleep(0.05)
                    require(payload.startswith(marker + b"instance:") and len(payload.split(b"instance:")[1].strip()) == 32,
                            "running payload does not match the independently inspected image")
                    instance = payload.split(b"instance:")[1].strip()
                    require(instance not in instances, "restart reused the prior application process")
                    instances.append(instance)
                    if len(instances) == 1:
                        viewer.call("device", "attach", app, "--", "/app", "--marker",
                                    as_json=False, refused="needs the operator role")
                        attached = operator.call("device", "attach", app, "--", "/app", "--marker", as_json=False)
                        require(attached.replace("\r\n", "\n") == marker.decode(),
                                "operator app attach did not return exact bytes from the owned image")
                    inventory = viewer.call("device", "apps", "list")
                    require(len(inventory) == 1 and inventory[0]["name"] == app and inventory[0]["runningState"] == "RUNNING",
                            "viewer did not observe the running app")
                    require(app in backend("tasks", "list", "--quiet").splitlines(), "running inventory has no backend task")
                    viewer.call("device", "apps", "stop", app, refused="needs the operator role")
                    with urllib.request.urlopen(f"http://127.0.0.1:{app_port}/", timeout=1) as response:
                        require(response.read() == payload, "viewer refusal disturbed the running app")
                    operator.call("device", "apps", "stop", app)
                    require(owner.call("device", "apps", "list")[0]["runningState"] == "STOPPED",
                            "operator stop did not persist stopped state")
                print(json.dumps({"runningApp": app, "version": version, "distinctInstances": [x.decode() for x in instances]}), flush=True)
        if lifecycle:
            # A normal foreground run uses AttachContainer/StartContainerWithStdin,
            # distinct from the existing device-attach exec assertion above.
            control_version, control_marker = "4.0.0", b"Auth Modes 4.0.0\n"
            (project / "marker").write_bytes(control_marker)
            (project / "wendy.json").write_text(json.dumps({
                "appId": app, "version": control_version, "platform": "linux",
                "entitlements": [{"type": "network", "mode": "host"}],
            }))
            access(operator, "closed", "operator")
            trusted_before_foreground = owner.call("device", "keys", "list")
            value = "ordinary-input-" + hashlib.sha256(root.name.encode()).hexdigest()[:12]
            command, environment = deployment(operator, project, "off", "--user-args=--stdin-echo")
            output, errors = root / "foreground.stdout", root / "foreground.stderr"
            forced = False
            with output.open("w") as stdout, errors.open("w") as stderr:
                process = subprocess.Popen(command, env=environment, stdin=subprocess.PIPE,
                                           stdout=stdout, stderr=stderr, text=True, start_new_session=True)
                try:
                    process.stdin.write(value + "\n")
                    process.stdin.flush()
                    deadline = time.monotonic() + 30
                    while True:
                        require(process.poll() is None, "foreground operator run ended before the app effect")
                        require(time.monotonic() < deadline, "foreground app did not expose its stdin value")
                        try:
                            with urllib.request.urlopen(f"http://127.0.0.1:{app_port}/", timeout=1) as response:
                                payload = response.read()
                        except OSError:
                            time.sleep(0.05)
                            continue
                        expected = re.escape(control_marker) + rb"instance:[0-9a-f]{32}\ninput:" + value.encode() + rb"\n"
                        if re.fullmatch(expected, payload):
                            break
                        require(re.fullmatch(re.escape(control_marker) + rb"instance:[0-9a-f]{32}\ninput:\n", payload),
                                "foreground HTTP response came from a different image or input")
                        time.sleep(0.05)
                    inventory = owner.call("device", "apps", "list")
                    require(len(inventory) == 1 and inventory[0]["name"] == app
                            and inventory[0]["version"] == control_version and inventory[0]["runningState"] == "RUNNING",
                            "foreground HTTP effect has no matching running app")
                    require(any(line.split()[0] == app and line.split()[-1] == "RUNNING"
                                for line in backend("tasks", "list").splitlines()[1:]),
                            "foreground app has no running backend task")
                    require(owner.call("device", "keys", "list") == trusted_before_foreground,
                            "ordinary foreground deployment changed trusted roles")
                    process.stdin.write("quit\n")
                    process.stdin.flush()
                    process.stdin.close()
                    process.wait(timeout=30)
                finally:
                    if process.poll() is None:
                        forced = True
                        os.killpg(process.pid, signal.SIGTERM)
                        try:
                            process.wait(timeout=5)
                        except subprocess.TimeoutExpired:
                            os.killpg(process.pid, signal.SIGKILL)
                            process.wait(timeout=5)
                    stdout.flush()
                    stderr.flush()
                    text, diagnostic = output.read_text(), errors.read_text()
                    require("PRIVATE KEY" not in text + diagnostic, "private key in foreground output")
                    print(json.dumps({"foregroundCommand": command, "caller": operator.name,
                                      "CLIProcessPID": process.pid, "exit": process.returncode,
                                      "forcedCleanup": forced, "stdout": text, "stderr": diagnostic}), flush=True)
            require(not forced and process.returncode == 0
                    and "Auth Modes accepted input " + value in text and "Auth Modes stdin complete" in text
                    and "stdin not attached" not in text + diagnostic,
                    "normal foreground stdin/stdout contract did not complete")
            inventory = owner.call("device", "apps", "list")
            require(len(inventory) == 1 and inventory[0]["runningState"] == "STOPPED",
                    "foreground app did not stop after its normal quit")
            digest = inspect_image(app, control_version, control_marker)
            require(digest != previous_digest, "foreground deployment retained the old image")
            previous_digest = digest
            print(json.dumps({"foregroundApp": app, "version": control_version,
                              "stdinValue": value, "observedHTTP": payload.decode(),
                              "completedNormally": True}), flush=True)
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
        command, environment = deployment(stranger, keyless_project, "off", "--deploy")
        result = subprocess.run(command, env=environment, text=True, capture_output=True, timeout=90)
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
        require(inspect_image(app, control_version, control_marker) == previous_digest,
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
        print("Production CLI registry deploy/update and exact app removal verified; "
              + ("ordinary start/stop/restart, app attach, foreground stdin and chunked delivery verified" if lifecycle else "no app was started"), flush=True)
    finally:
        try:
            # Both exact app names were absent initially; clean partial imports
            # and any opted-in tasks without touching pre-existing refs.
            for owned_app in owned_apps:
                if owned_app in backend("containers", "list", "--quiet").splitlines():
                    if owned_app in backend("tasks", "list", "--quiet").splitlines():
                        # Exact IDs were absent before mutation. Stop/reap only
                        # this run's harmless workload, including failed starts.
                        if any(line.split()[0] == owned_app and line.split()[-1] == "RUNNING"
                               for line in backend("tasks", "list").splitlines()[1:]):
                            backend("tasks", "kill", "--signal", "SIGTERM", owned_app)
                        deadline = time.monotonic() + 10
                        while any(line.split()[0] == owned_app and line.split()[-1] == "RUNNING"
                                  for line in backend("tasks", "list").splitlines()[1:]):
                            require(time.monotonic() < deadline, "owned task did not stop during cleanup")
                            time.sleep(0.05)
                        backend("tasks", "delete", owned_app)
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
    parser.add_argument("--seed", action="store_true")
    parser.add_argument("--recover-store", action="store_true")
    parser.add_argument("--interactive", action="store_true")
    parser.add_argument("--desktop-close-validation", action="store_true")
    parser.add_argument("--registry-fixture", type=Path)
    parser.add_argument("--namespace-fixture", type=Path)
    parser.add_argument("--offline-enrolled", action="store_true")
    parser.add_argument("--legacy-fixture", type=Path)
    parser.add_argument("--sudo-fixture", type=Path)
    args = parser.parse_args()
    receipt_root = args.artifacts.resolve()
    receipt_root.mkdir(parents=True, exist_ok=True)
    if os.environ.get("GOCOVERDIR"):
        require(receipt_root == Path(os.environ["GOCOVERDIR"]).resolve().parent.parent,
                "artifact and native coverage test identities differ")
    receipt = receipt_root / "auth-modes-agent-processes.json"
    directory, fixture, agents = None, None, []
    namespace, namespace_owned = None, False

    def interrupted(_signal, _frame):
        raise InterruptedError("scenario interrupted; cleaning up its private Agent")

    signal.signal(signal.SIGTERM, interrupted)
    try:
        with tempfile.TemporaryDirectory(prefix="auth-modes-agent-", dir="/tmp" if args.registry_fixture else Path.cwd()) as directory:
            try:
                if args.sudo_fixture:
                    sudo_identity_journey(args.cli.resolve(), receipt_root, args.sudo_fixture)
                elif args.legacy_fixture:
                    require(args.agent is not None and os.environ.get("WENDY_E2E_AUTH_MODES_DISPOSABLE_AGENT") == "true",
                            "legacy compatibility requires the explicitly disposable guest")
                    legacy_journey(Path(directory), args.agent.resolve(), args.cli.resolve(), receipt_root, args.legacy_fixture)
                elif args.desktop_close_validation:
                    desktop_close_validation(Path(directory), args.cli.resolve())
                elif args.installer_validation:
                    installer_validation(Path(directory), args.cli.resolve())
                else:
                    require(args.agent is not None, "provide the production Agent binary")
                    require(os.environ.get("WENDY_E2E_AUTH_MODES_DISPOSABLE_AGENT") == "true",
                            "production Agent lifecycle requires an explicitly disposable guest")
                    if args.registry_fixture:
                        fixture = registry_journey(Path(directory), args.agent.resolve(), args.cli.resolve(),
                                                   receipt, args.registry_fixture, agents)
                    else:
                        namespace = namespace_fixture(args.namespace_fixture) if args.namespace_fixture else None
                        if namespace:
                            occupied = namespace_files(namespace, "import pathlib,json;paths=['/var/lib/wendy/agent-control/agent.sock','/var/lib/wendy/sensor-read/sensors.sock','/run/wendy-agent/remote-seen.lan','/run/wendy-agent/cloud-enrolled'];print(json.dumps([p for p in paths if pathlib.Path(p).exists()]))")
                            require(not occupied, "private namespace contains pre-existing sockets or PID markers")
                            namespace_owned = True
                            template = (Path(__file__).resolve().parents[3] / "packaging/linux/avahi/wendy-agent.service").read_text()
                            namespace["avahiInode"] = namespace_files(namespace, "import pathlib,json,os;p=pathlib.Path('/etc/avahi/services/wendy-agent.service');f=p.open('x');f.write(" + repr(template) + ");f.close();p.chmod(0o644);print(json.dumps([p.stat().st_dev,p.stat().st_ino]))")
                        fixture = Agent(Path(directory), args.agent.resolve(), receipt, namespace=namespace)
                        agents.append(fixture)
                        if args.offline_enrolled:
                            require(namespace is not None, "offline Enrolled setup requires its private LAN fixture")
                            offline_enrolled_journey(Path(directory), fixture, args.cli.resolve(), namespace)
                        elif args.namespace_fixture:
                            namespace_journey(Path(directory), fixture, args.cli.resolve(), namespace)
                        elif args.interactive:
                            interactive_journey(Path(directory), fixture, args.cli.resolve())
                        elif args.recover_store:
                            recover_store_journey(Path(directory), fixture, args.cli.resolve())
                        elif args.seed:
                            seed_journey(Path(directory), fixture, args.cli.resolve())
                        else:
                            journey(Path(directory), fixture, args.cli.resolve())
            finally:
                for created in agents:
                    if created.process is not None:
                        created.reap()
    finally:
        records = [record for created in agents for record in created.records]
        if namespace_owned:
            namespace_cleanup(namespace, [record["pid"] for record in records])
        if agents:
            receipt.write_text(json.dumps(records, indent=2) + "\n")
        legacy_receipt = receipt_root / "auth-modes-legacy-agent-processes.json"
        legacy_records = json.loads(legacy_receipt.read_text()) if legacy_receipt.exists() else []
        legacy_reaped = (not args.legacy_fixture or bool(legacy_records)) and all(r["reaped"] for r in legacy_records)
        cleanup = {"LegacyAgentProcessCount": len(legacy_records), "temporaryRootRemoved": directory is not None and not Path(directory).exists(),
                   "allAgentsReaped": legacy_reaped and all(created.process is None for created in agents),
                   "AgentProcessCount": len(records)}
        (receipt_root / "auth-modes-agent-cleanup.json").write_text(json.dumps(cleanup, indent=2) + "\n")
        print(json.dumps({"cleanup": cleanup}), flush=True)
        require(cleanup["temporaryRootRemoved"] and cleanup["allAgentsReaped"], "private fixture cleanup incomplete")
