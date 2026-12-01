"""Exercise the documented doctor reports against the serving fixture and private Docker."""
import json
import os
from pathlib import Path
import platform
import shlex
import socket
import subprocess
import sys
import tempfile
import time
import uuid

sys.path.insert(0, str(Path(__file__).resolve().parent))
from hook_resources import verify_docker_socket

DEVICE = "127.0.0.1:50051"
DOCKER = "unix:///run/docker.sock"
HEALTHY = {
    "cli_config": ("pass", False, "config_readable"),
    "project": ("pass", True, "project_valid"),
    "docker_executable": ("pass", True, "docker_executable_available"),
    "docker_daemon": ("pass", True, "docker_daemon_available"),
    "docker_buildx": ("pass", True, "docker_buildx_available"),
    "selected_target": ("pass", True, "target_selected"),
    "device_reachable": ("pass", True, "endpoint_reachable"),
    "wendy_agent": ("pass", False, "agent_responding"),
    "authentication": ("not_required", False, "local_unprovisioned"),
}
FAILURES = {
    "manifest": {"project": ("fail", True, "project_invalid")},
    "docker": {"docker_daemon": ("fail", True, "docker_daemon_unavailable")},
    "endpoint": {
        "device_reachable": ("fail", True, "target_unreachable"),
        "wendy_agent": ("unknown", False, "agent_unverified"),
        "authentication": ("unknown", False, "auth_not_validated"),
    },
}


def require(ok, message):
    if not ok:
        raise ValueError(message)


def check_report(report, phase, version, arch):
    require(type(report["schema_version"]) is int and report["schema_version"] == 1
            and (report["cli_version"], report["os"], report["arch"]) == (version, "linux", arch),
            "incorrect schema or CLI platform")
    rows = {row["id"]: row for row in report["checks"]}
    require(len(rows) == len(report["checks"]), "duplicate check ID")
    for key, row in rows.items():
        require(type(row["required"]) is bool and row["message"].strip() and row["code"].strip()
                and row["status"] in {"pass", "fail", "unknown", "not_required"}, key)
        if row["status"] == "fail":
            require(row["remediation"].strip(), f"missing remediation for {key}")
    failed = {k for k, row in rows.items() if row["required"] and row["status"] == "fail"}
    require(report["ok"] is (not failed), "summary disagrees with required failures")
    if phase == "deadline":
        row = rows["diagnostics"]
        require("diagnostics" in failed and row["code"] == "diagnostic_timeout", "wrong deadline failure")
        return
    expected = HEALTHY | FAILURES.get(phase, {})
    for key, wanted in expected.items():
        row = rows[key]
        require((row["status"], row["required"], row["code"]) == wanted, f"{key}: {row}")
    require(failed == {k for k, (status, required, _) in expected.items() if required and status == "fail"},
            f"unexpected required failures: {failed}")
    for key in ("qemu_executable", "qemu_firmware"):
        row = rows[key]
        require(not row["required"] and row["status"] in {"pass", "fail"}, f"{key}: {row}")


def check_human(output):
    lines = output.splitlines()
    require(lines[0] == "Wendy setup" and "No blocking issues found in the checks performed." in lines,
            "missing healthy human summary")
    start = lines.index("Ready") + 1
    ready = []
    for line in lines[start:]:
        if not line.strip():
            break
        status, label = line.strip().split(maxsplit=1)
        require(status == "OK", f"unexpected Ready row: {line}")
        ready.append(label)
    for name in ("Project", "Docker CLI", "Docker engine", "Docker Buildx", "Selected device",
                 "Device connection", "Wendy Agent"):
        require(ready.count(name) == 1, f"missing or duplicated Ready row for {name}")


def snapshot(directory):
    return {p.relative_to(directory): p.read_bytes() if p.is_file() else None
            for p in directory.rglob("*")}


def docker_inventory(env):
    commands = {
        "containers": ["ps", "-a", "--no-trunc", "--format", "{{.ID}} {{.Names}} {{.State}}"],
        "images": ["image", "ls", "-a", "--no-trunc", "--format", "{{.Repository}}:{{.Tag}} {{.ID}}"],
        "volumes": ["volume", "ls", "-q"],
        "networks": ["network", "ls", "--no-trunc", "--format", "{{.ID}} {{.Name}}"],
    }
    return {
        kind: sorted(subprocess.check_output(["docker", *args], text=True, env=env, timeout=8).splitlines())
        for kind, args in commands.items()
    }


def exercise(project, private):
    verify_docker_socket()
    marker = "doctor-" + str(uuid.uuid4())
    hook = private / marker
    manifest = project / "wendy.json"
    original = manifest.read_bytes()
    cfg = json.loads(original)
    require(cfg["appId"] == project.name and project.name == "e2e-" + str(uuid.UUID(project.name[4:])),
            "unexpected fixture project")
    require("hooks" not in cfg, "fixture already has hooks")
    cfg["hooks"] = {"postStart": {"cli": shlex.join(["touch", str(hook)])}}
    config = private / "config"
    config.mkdir()
    (config / "config.json").write_text(json.dumps({"doctorControl": marker}))
    docker_config = private / "docker"
    docker_config.mkdir()
    env = dict(os.environ, WENDY_CONFIG_DIR=str(config), DOCKER_CONFIG=str(docker_config),
               DOCKER_HOST=DOCKER, WENDY_RUN_NO_CLOUD_FALLBACK="1", WENDY_ANALYTICS="false")
    for key in ("DOCKER_CONTEXT", "DOCKER_TLS_VERIFY", "DOCKER_CERT_PATH"):
        env.pop(key, None)
    # The independent version query may perform normal CLI housekeeping.
    version_line = subprocess.check_output(["wendy", "--version"], text=True, timeout=8,
                                           env=dict(env, WENDY_CONFIG_DIR=str(private / "version"))).strip()
    require(version_line.startswith("wendy version "), version_line)
    version = version_line.removeprefix("wendy version ")
    arch = {"aarch64": "arm64", "x86_64": "amd64"}[platform.machine()]
    original_project, original_config = snapshot(project), snapshot(config)
    before = docker_inventory(env)
    print(f"Initial Docker inventory: {before}", flush=True)
    absent = private / "disconnected.sock"

    def diagnose(phase, device=DEVICE, docker=DOCKER):
        human = phase == "human"
        args = ["wendy", "--json=false", "--device", device,
                "doctor", "--project", str(project)]
        if not human:
            args += ["--report"]
        if phase == "deadline":
            args += ["--timeout", "1ns"]
        inputs = snapshot(project)
        started = time.monotonic()
        result = subprocess.run(args, env=dict(env, DOCKER_HOST=docker), stdin=subprocess.DEVNULL,
                                text=True, capture_output=True, timeout=5 if phase == "deadline" else 25)
        private_values = (marker, project.name, str(project), str(private), "127.0.0.1", "/run/docker.sock")
        require(all(v not in result.stdout + result.stderr for v in private_values),
                f"{phase}: fixture detail disclosed")
        print(f"{phase}: exit={result.returncode} elapsed={time.monotonic()-started:.3f}s\n"
              f"stdout:\n{result.stdout}stderr:\n{result.stderr}", flush=True)
        failed = phase in FAILURES or phase == "deadline"
        require(result.returncode == int(failed), f"{phase}: unexpected exit")
        if human:
            check_human(result.stdout)
        else:
            report = json.loads(result.stdout)
            require(all(v not in str(report) for v in private_values), f"{phase}: encoded fixture detail disclosed")
            check_report(report, phase, version, arch)
        require(snapshot(project) == inputs and snapshot(config) == original_config
                and not hook.exists(), f"{phase}: doctor changed fixture state")

    try:
        healthy = json.dumps(cfg).encode()
        manifest.write_bytes(healthy)
        diagnose("healthy")
        manifest.write_bytes(('{"' + marker + '":').encode())
        diagnose("manifest")
        manifest.write_bytes(healthy)
        with socket.socket() as unused:
            unused.bind(("127.0.0.1", 0))  # Hold an endpoint that cannot accept a TCP connection.
            diagnose("endpoint", device=f"127.0.0.1:{unused.getsockname()[1]}")
        require(not absent.exists(), "Docker control socket exists")
        diagnose("docker", docker="unix://" + str(absent))
        diagnose("deadline")
        diagnose("recovered")
        diagnose("human")
        after = docker_inventory(env)
        print(f"Final Docker inventory: {after}", flush=True)
        require(after == before, "Docker resource inventory changed")
    finally:
        manifest.write_bytes(original)
    require(snapshot(project) == original_project, "project was not restored exactly")


if __name__ == "__main__":
    with tempfile.TemporaryDirectory(prefix="wendy-doctor-") as tmp:
        exercise(Path(sys.argv[1]).resolve(strict=True), Path(tmp))
