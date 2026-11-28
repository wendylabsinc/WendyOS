#!/usr/bin/env python3
"""Stage supplied simulator builds, verify boot, and retain a rollback build.

This is a host-side simulation lifecycle. It does not implement vendor OTA or
flash physical devices. Process adapters must launch a local simulator/emulator.
"""
import argparse
from contextlib import contextmanager
from dataclasses import dataclass
import fcntl
import hashlib
import json
import math
import os
from pathlib import Path
import re
import shutil
import signal
import subprocess
import time
import uuid

SCHEMA = "wendy.simulator-build.v1"
ROOT = Path(__file__).resolve().parents[3]
KINDS = ("go2", "ip-camera", "esp32-sensorlink")


class UpdateError(RuntimeError):
    pass


def digest(path):
    with path.open("rb") as source:
        return hashlib.file_digest(source, "sha256").hexdigest()


def atomic_json(path, value):
    temporary = path.with_suffix(".tmp")
    with temporary.open("w") as target:
        json.dump(value, target, indent=2)
        target.write("\n")
        target.flush()
        os.fsync(target.fileno())
    temporary.replace(path)
    fd = os.open(path.parent, os.O_RDONLY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def identifier(value):
    if not isinstance(value, str) or not re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9_.-]{0,79}", value):
        raise ValueError("device and artifact names must be 1..80 letters, digits, dots, underscores or hyphens")
    return value


def validate(manifest):
    if not isinstance(manifest, dict):
        raise ValueError("build manifest must be a JSON object")
    if manifest.get("schema") != SCHEMA or manifest.get("device_kind") not in KINDS:
        raise ValueError("unknown build schema or device kind")
    if not isinstance(manifest.get("version"), str) or not manifest["version"].strip():
        raise ValueError("build version is required")
    backend = manifest.get("backend")
    if backend == "model":
        if not isinstance(manifest.get("reason"), str) or not manifest["reason"].strip():
            raise ValueError("modeled firmware requires an explicit reason")
        if "files" in manifest or "boot" in manifest:
            raise ValueError("a modeled build cannot claim executable artifacts")
        return
    if backend != "process":
        raise ValueError("backend must be process or model; there is no automatic fallback")
    files = manifest.get("files")
    if not isinstance(files, dict) or not files:
        raise ValueError("process builds require hashed artifact files")
    for name, item in files.items():
        identifier(name)
        if not isinstance(item, dict) or not isinstance(item.get("path"), str):
            raise ValueError("each artifact requires a path")
        if not isinstance(item.get("sha256"), str) or not re.fullmatch(r"[a-f0-9]{64}", item["sha256"]):
            raise ValueError("each artifact requires a SHA-256 digest")
    boot = manifest.get("boot", {})
    if not isinstance(boot, dict):
        raise ValueError("boot must be a JSON object")
    argv, ready, timeout = boot.get("argv"), boot.get("ready_text"), boot.get("timeout_seconds")
    if not isinstance(argv, list) or not argv or any(not isinstance(s, str) or not s for s in argv):
        raise ValueError("boot.argv must be a nonempty argument array")
    if not isinstance(ready, str) or not ready.strip() or len(ready) > 4096:
        raise ValueError("boot.ready_text must identify readiness for this supplied build")
    if isinstance(timeout, bool) or not isinstance(timeout, (int, float)) or not math.isfinite(timeout) or not 0 < timeout <= 300:
        raise ValueError("boot.timeout_seconds must be greater than zero and at most 300")
    # Artifact references must be whole arguments. This keeps paths with spaces
    # intact and avoids shell expansion or accidental formatting of JSON args.
    used = set()
    for arg in argv:
        if arg.startswith("{") and arg.endswith("}"):
            name = arg[1:-1]
            if name not in files:
                raise ValueError(f"unknown boot artifact: {name}")
            used.add(name)
    if not used:
        raise ValueError("boot command must reference a supplied artifact")


@dataclass
class Session:
    evidence: str
    log: Path
    directory: Path
    process: subprocess.Popen | None = None


def reap(process):
    # The process group can outlive its leader.
    try:
        os.killpg(process.pid, signal.SIGTERM)
    except ProcessLookupError:
        pass
    except PermissionError:
        # Darwin can report EPERM for a group whose leader just exited.
        process.wait(timeout=1)
    try:
        process.wait(timeout=1)
    except subprocess.TimeoutExpired:
        pass
    try:
        os.killpg(process.pid, signal.SIGKILL)
    except ProcessLookupError:
        pass
    except PermissionError:
        process.wait(timeout=1)
    process.wait()


class Lab:
    def __init__(self, root):
        self.root = Path(root).expanduser().resolve()
        if self.root.is_relative_to(ROOT):
            raise ValueError("simulation state and build artifacts must be outside the repository")
        self.root.mkdir(parents=True, exist_ok=True, mode=0o700)

    def device_dir(self, device):
        return self.root / "devices" / identifier(device)

    @contextmanager
    def locked(self, device):
        directory = self.device_dir(device)
        directory.mkdir(parents=True, exist_ok=True)
        with (directory / "lock").open("a") as lock:
            try:
                fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            except BlockingIOError as exc:
                raise UpdateError("device has a running boot or update; close it before updating") from exc
            try:
                yield directory
            finally:
                fcntl.flock(lock, fcntl.LOCK_UN)

    def status(self, device):
        path = self.device_dir(device) / "state.json"
        if path.exists():
            return json.loads(path.read_text())
        return {"schema": "wendy.simulator-device.v1", "device": device, "origin": "simulated",
                "generation": 0, "active": None, "previous": None, "last_attempt": None}

    def stage(self, directory, manifest):
        # Freeze input objects as well as bytes. No caller mutation can change a
        # retained build after hashing it.
        manifest = json.loads(json.dumps(manifest))
        validate(manifest)
        build_id = uuid.uuid4().hex
        build = directory / "builds" / build_id
        build.mkdir(parents=True)
        if manifest["backend"] == "process":
            (build / "files").mkdir()
            for name, item in manifest["files"].items():
                source = Path(item["path"]).expanduser().resolve()
                destination = build / "files" / name
                if not source.is_file():
                    raise ValueError(f"artifact is not a regular file: {name}")
                shutil.copyfile(source, destination)
                if digest(destination) != item["sha256"]:
                    raise ValueError(f"artifact digest mismatch: {name}")
                destination.chmod(0o700 if os.access(source, os.X_OK) else 0o600)
                item["path"] = "files/" + name
        atomic_json(build / "manifest.json", manifest)
        return {"build_id": build_id, "version": manifest["version"],
                "device_kind": manifest["device_kind"], "backend": manifest["backend"],
                "manifest_sha256": digest(build / "manifest.json")}

    @contextmanager
    def start(self, directory, build_ref, attempt):
        build = directory / "builds" / build_ref["build_id"]
        if digest(build / "manifest.json") != build_ref["manifest_sha256"]:
            raise UpdateError("retained build manifest changed")
        manifest = json.loads((build / "manifest.json").read_text())
        validate(manifest)
        run = directory / "runs" / attempt
        run.mkdir(parents=True)
        log = run / "boot.log"
        if manifest["backend"] == "model":
            log.write_text("Modeled boot only: " + manifest["reason"] + "\n")
            yield Session("modeled", log, run)
            return
        paths = {}
        for name, item in manifest["files"].items():
            source = build / item["path"]
            if digest(source) != item["sha256"]:
                raise UpdateError(f"retained artifact changed: {name}")
            destination = run / name
            shutil.copy2(source, destination)
            if digest(destination) != item["sha256"]:
                raise UpdateError(f"boot artifact changed while copying: {name}")
            paths[name] = str(destination)
        boot = manifest["boot"]
        argv = [paths[arg[1:-1]] if arg.startswith("{") and arg.endswith("}") else arg for arg in boot["argv"]]
        env = dict(os.environ, ESP_EMU_DISABLE_AUTOUPDATES="1", WENDY_SIMULATION="1",
                   WENDY_SIM_DEVICE_KIND=manifest["device_kind"], WENDY_SIM_BUILD_VERSION=manifest["version"],
                   WENDY_SIM_BOOT_ID=attempt)
        atomic_json(run / "launch.json", {"argv": argv, "build": build_ref, "origin": "simulated"})
        with log.open("wb") as output:
            process = subprocess.Popen(argv, cwd=run, env=env, stdin=subprocess.DEVNULL,
                                       stdout=output, stderr=subprocess.STDOUT, start_new_session=True)
            session = Session("supplied-build", log, run, process)
            deadline = time.monotonic() + boot["timeout_seconds"]
            seen = b""
            ready = boot["ready_text"].encode()
            try:
                with log.open("rb") as reader:
                    while True:
                        chunk = reader.read(65536)
                        seen = (seen + chunk)
                        code = process.poll()
                        if code is not None and code != 0:
                            raise UpdateError(f"supplied build exited {code}; see {log}")
                        if ready in seen:
                            break
                        seen = seen[-len(ready):]
                        if code is not None and not chunk:
                            raise UpdateError(f"supplied build exited without readiness; see {log}")
                        if time.monotonic() >= deadline:
                            raise UpdateError(f"boot readiness deadline exceeded; see {log}")
                        time.sleep(.01)
                yield session
            finally:
                reap(process)

    def update(self, device, manifest, fault=None):
        if fault not in (None, "interrupted-transfer", "failed-boot"):
            raise ValueError("unknown update fault")
        with self.locked(device) as directory:
            state = self.status(device)
            attempt = {"id": uuid.uuid4().hex, "operation": "update", "status": "failed",
                       "evidence": "modeled" if isinstance(manifest, dict) and manifest.get("backend") == "model" else "supplied-build",
                       "fault": fault}
            try:
                validate(manifest)
                if state["active"] and state["active"]["device_kind"] != manifest["device_kind"]:
                    raise ValueError("candidate device kind differs from installed device")
                candidate = self.stage(directory, manifest)
                attempt["candidate"] = candidate
                if fault == "interrupted-transfer":
                    raise UpdateError("injected interruption before activation")
                if fault == "failed-boot":
                    raise UpdateError("injected boot failure")
                with self.start(directory, candidate, attempt["id"]) as session:
                    attempt["log"] = str(session.log.relative_to(self.root))
                state["previous"], state["active"] = state["active"], candidate
                state["generation"] += 1
                attempt["status"] = "ready"
            except (ValueError, OSError, UpdateError) as exc:
                attempt["error"] = str(exc)
                raise UpdateError(str(exc)) from exc
            finally:
                state["last_attempt"] = attempt
                (directory / "attempts").mkdir(exist_ok=True)
                atomic_json(directory / "attempts" / (attempt["id"] + ".json"), attempt)
                atomic_json(directory / "state.json", state)
            return state

    def rollback(self, device):
        with self.locked(device) as directory:
            state = self.status(device)
            if not state["previous"]:
                raise UpdateError("device has no previous build")
            candidate = state["previous"]
            attempt = {"id": uuid.uuid4().hex, "operation": "rollback", "status": "failed",
                       "candidate": candidate, "evidence": "modeled" if candidate["backend"] == "model" else "supplied-build"}
            try:
                with self.start(directory, candidate, attempt["id"]) as session:
                    attempt["log"] = str(session.log.relative_to(self.root))
                state["active"], state["previous"] = candidate, state["active"]
                state["generation"] += 1
                attempt["status"] = "ready"
            except (ValueError, OSError, UpdateError) as exc:
                attempt["error"] = str(exc)
                raise UpdateError(str(exc)) from exc
            finally:
                state["last_attempt"] = attempt
                (directory / "attempts").mkdir(exist_ok=True)
                atomic_json(directory / "attempts" / (attempt["id"] + ".json"), attempt)
                atomic_json(directory / "state.json", state)
            return state

    @contextmanager
    def boot(self, device):
        with self.locked(device) as directory:
            state = self.status(device)
            if not state["active"]:
                raise UpdateError("device has no active build")
            with self.start(directory, state["active"], uuid.uuid4().hex) as session:
                yield session


def load_manifest(path):
    manifest = json.loads(path.read_text())
    validate(manifest)
    for item in manifest.get("files", {}).values():
        item["path"] = str((path.parent / item["path"]).resolve())
    return manifest


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--state", required=True, type=Path, help="simulation state directory outside the repository")
    parser.add_argument("--device", required=True, help="local simulator instance name")
    sub = parser.add_subparsers(dest="operation", required=True)
    update = sub.add_parser("update", help="stage a supplied build and verify readiness before activation")
    update.add_argument("manifest", type=Path)
    update.add_argument("--fault", choices=("interrupted-transfer", "failed-boot"))
    sub.add_parser("status")
    sub.add_parser("rollback")
    boot = sub.add_parser("boot", help="run the active build for a bounded test session")
    boot.add_argument("--seconds", type=float, default=30)
    args = parser.parse_args()
    try:
        lab = Lab(args.state)
        if args.operation == "update":
            result = lab.update(args.device, load_manifest(args.manifest.resolve()), args.fault)
        elif args.operation == "rollback":
            result = lab.rollback(args.device)
        elif args.operation == "status":
            result = lab.status(args.device)
        else:
            if not math.isfinite(args.seconds) or not 0 < args.seconds <= 3600:
                raise ValueError("seconds must be greater than zero and at most 3600")
            with lab.boot(args.device) as session:
                print(json.dumps({"ready": True, "evidence": session.evidence, "log": str(session.log)}), flush=True)
                deadline = time.monotonic() + args.seconds
                while time.monotonic() < deadline:
                    if session.process and session.process.poll() is not None:
                        if session.process.returncode:
                            raise UpdateError(f"build exited {session.process.returncode}")
                        break
                    time.sleep(min(.1, max(0, deadline-time.monotonic())))
            return 0
        print(json.dumps(result, indent=2))
        return 0
    except (ValueError, OSError, UpdateError) as exc:
        print(json.dumps({"error": str(exc)}))
        return 1
    except KeyboardInterrupt:
        return 130


if __name__ == "__main__":
    raise SystemExit(main())
