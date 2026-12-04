"""An ordinary public-CLI journey against disposable production Agent processes.

No Go test server participates. The runner's managed Agent and its reset/export
PID are untouched. Each fixture Agent exits normally before its counters are
verified; all processes use the runner's exact Agent binary and source map.
"""

import argparse
import datetime
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import signal
import socket
import subprocess
import tempfile
import time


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
    def __init__(self, root, binary, receipt, namespace=None):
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


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("--agent", type=Path)
    parser.add_argument("--cli", type=Path, required=True)
    parser.add_argument("--artifacts", type=Path, required=True)
    parser.add_argument("--recover-store", action="store_true")
    parser.add_argument("--namespace-fixture", type=Path)
    parser.add_argument("--offline-enrolled", action="store_true")
    args = parser.parse_args()
    if not (args.offline_enrolled or args.namespace_fixture or args.recover_store):
        parser.error("select an explicit remaining journey; the default ownership journey is native Swift")
    if args.namespace_fixture and not args.offline_enrolled:
        parser.error("private Closed LAN discovery is native Swift; namespace fixture remains for offline Enrolled")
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
        with tempfile.TemporaryDirectory(prefix="auth-modes-agent-", dir=Path.cwd()) as directory:
            try:
                require(args.agent is not None, "provide the production Agent binary")
                require(os.environ.get("WENDY_E2E_AUTH_MODES_DISPOSABLE_AGENT") == "true",
                        "production Agent lifecycle requires an explicitly disposable guest")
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
                elif args.recover_store:
                    recover_store_journey(Path(directory), fixture, args.cli.resolve())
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
        cleanup = {"temporaryRootRemoved": directory is not None and not Path(directory).exists(),
                   "allAgentsReaped": all(created.process is None for created in agents),
                   "AgentProcessCount": len(records)}
        (receipt_root / "auth-modes-agent-cleanup.json").write_text(json.dumps(cleanup, indent=2) + "\n")
        print(json.dumps({"cleanup": cleanup}), flush=True)
        require(cleanup["temporaryRootRemoved"] and cleanup["allAgentsReaped"], "private fixture cleanup incomplete")
