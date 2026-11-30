"""Prepare the two legacy resource programs and reclaim their private build resources."""
import argparse
import json
import os
from pathlib import Path
import re
import shutil
import signal
import socket
import struct
import subprocess
import time

FIXTURES = Path(__file__).resolve().parents[2] / ".github/ci-tests"


def require(condition, message):
    if not condition:
        raise ValueError(message)


def private_runtime(env):
    # The Swift before hook has verified the managed Agent and containerd.
    # Buildx has its own socket and can otherwise target a different machine.
    for key in ("DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_CONFIG", "BUILDX_CONFIG",
                "BUILDKIT_HOST", "BUILDX_BUILDER", "WENDY_AGENT_SOCKET"):
        require(not os.environ.get(key), f"unset {key} in the managed fixture")
    with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as client:
        client.connect("/run/docker.sock")
        pid, _, _ = struct.unpack("3i", client.getsockopt(socket.SOL_SOCKET, socket.SO_PEERCRED, 12))
    require(Path("/proc/self/ns/mnt").samefile(f"/proc/{pid}/ns/mnt"), "Docker is outside the private mount namespace")
    require(Path(f"/proc/{pid}/exe").samefile(shutil.which("dockerd")), "unexpected Docker socket owner")
    controllers = set(Path("/sys/fs/cgroup/cgroup.controllers").read_text().split())
    require({"cpu", "memory", "pids"} <= controllers, f"missing cgroup v2 controllers: {controllers}")
    info = json.loads(subprocess.check_output(["docker", "info", "--format", "{{json .}}"], env=env, timeout=30))
    for key in ("MemoryLimit", "CpuCfsPeriod", "CpuCfsQuota", "PidsLimit"):
        require(info.get(key) is True, f"Docker runtime lacks {key}")
    print("Private Docker runtime supports memory, CPU quota/period and PIDs", flush=True)


def check_resources(app, multiservice, env, cleanup):
    """Each removal is limited to an exact identity checked before deployment."""
    services = ("api", "db") if multiservice else ()
    ids = {app} | {f"{app}_{s}" for s in services}
    repos = {f"{app}-{s}" for s in services} if services else {app}
    tags = {f"{prefix}{repo}:latest" for repo in repos
            for prefix in ("", "localhost:5000/", "docker.io/library/")}
    builders = {app + suffix for suffix in ("", "-oci", "-mtls")}
    nodes = {"buildx_buildkit_" + b + "0" for b in builders}
    ctr = ["ctr", "--address", "/run/containerd/containerd.sock", "-n", "default"]
    failures = []

    def group(list_cmd, wanted, remove_cmd):
        def found():
            output = subprocess.check_output(list_cmd, text=True, env=env, timeout=30)
            return wanted.intersection(output.splitlines())
        try:
            present = found()
            print(f"{' '.join(list_cmd)}: owned={sorted(present)}", flush=True)
            if cleanup and present:
                for item in sorted(present):
                    try:
                        subprocess.run([*remove_cmd, item], env=env, check=True, timeout=30)
                    except (OSError, subprocess.SubprocessError) as error:
                        failures.append(str(error))
                present = found()
            if present:
                failures.append(f"{list_cmd}: unexpected {sorted(present)}")
        except (OSError, subprocess.SubprocessError) as error:
            failures.append(str(error))

    group([*ctr, "tasks", "ls", "-q"], ids, [*ctr, "tasks", "rm", "--force"])
    group([*ctr, "containers", "ls", "-q"], ids, [*ctr, "containers", "rm"])
    group([*ctr, "images", "ls", "-q"], tags, [*ctr, "images", "rm"])
    group(["docker", "image", "ls", "--format", "{{.Repository}}:{{.Tag}}"], tags, ["docker", "image", "rm"])
    group(["docker", "buildx", "ls", "--format", "{{.Name}}"], builders, ["docker", "buildx", "rm"])
    group(["docker", "ps", "-a", "--format", "{{.Names}}"], nodes, ["docker", "rm", "--force"])
    group(["docker", "volume", "ls", "-q"], {n + "_state" for n in nodes}, ["docker", "volume", "rm"])
    require(not failures, "\n".join(failures))


def check_service_exits(app):
    # The public group result carries at most one service's exit. Read the
    # Agent's persisted labels from each exact private container independently.
    for service in ("db", "api"):
        container = f"{app}_{service}"
        command = ["ctr", "--address", "/run/containerd/containerd.sock", "-n", "default",
                   "containers", "info", container]
        for attempt in range(6):
            info = json.loads(subprocess.check_output(command, timeout=5))
            labels = info["Labels"]
            require(info["ID"] == container and labels.get("sh.wendy/app.id") == app
                    and labels.get("sh.wendy/service") == service, f"unexpected container identity for {container}")
            code = labels.get("sh.wendy/exit.code")
            reason = labels.get("sh.wendy/exit.reason")
            if code is not None or reason is not None or attempt == 5:
                break
            time.sleep(1)
        print(f"{container}: exit.code={code}, exit.reason={reason}", flush=True)
        require((code, reason) == ("0", "exited"), f"{container} has no recorded clean exit")


def own_windows_job():
    # Attach this one-shot helper before starting Wendy so all descendants
    # enter the job at creation. Windows closes its sole handle on helper exit,
    # including forcible termination by the outer runner.
    import ctypes
    from ctypes import wintypes
    size = ctypes.c_size_t

    class BasicLimits(ctypes.Structure):
        _fields_ = [("processTime", ctypes.c_int64), ("jobTime", ctypes.c_int64),
                    ("flags", wintypes.DWORD), ("minWorkingSet", size), ("maxWorkingSet", size),
                    ("activeProcesses", wintypes.DWORD), ("affinity", size),
                    ("priority", wintypes.DWORD), ("scheduling", wintypes.DWORD)]

    class ExtendedLimits(ctypes.Structure):
        _fields_ = [("basic", BasicLimits), ("ioCounters", ctypes.c_uint64 * 6),
                    ("memoryLimitsAndPeaks", size * 4)]

    kernel = ctypes.WinDLL("kernel32", use_last_error=True)
    kernel.CreateJobObjectW.restype = wintypes.HANDLE
    job = kernel.CreateJobObjectW(None, None)
    if not job:
        raise ctypes.WinError(ctypes.get_last_error())
    limits = ExtendedLimits()
    limits.basic.flags = 0x2000  # JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
    handle = wintypes.HANDLE(job)
    if not kernel.SetInformationJobObject(handle, 9, ctypes.byref(limits), ctypes.sizeof(limits)):
        raise ctypes.WinError(ctypes.get_last_error())
    if not kernel.AssignProcessToJobObject(handle, wintypes.HANDLE(-1)):
        raise ctypes.WinError(ctypes.get_last_error())


def attached_run(project, device, env, managed):
    args = ["wendy", "run", "--device", device, "--prefix", str(project), "--no-restart", "--skip-cloud-registration"]
    if managed:
        args += ["--builder", "docker"]
    print("Running", args, flush=True)
    if os.name == "nt":
        own_windows_job()
        subprocess.run(args, stdin=subprocess.DEVNULL, env=env, timeout=240, check=True)
        return

    child = None
    interrupted = None

    def interrupt(signum, frame):
        nonlocal interrupted
        interrupted = signum
        if child is not None:
            raise InterruptedError(f"attached run interrupted by signal {signum}")

    signals = (signal.SIGTERM, signal.SIGINT, signal.SIGHUP)
    previous = {sig: signal.signal(sig, interrupt) for sig in signals}
    try:
        child = subprocess.Popen(args, stdin=subprocess.DEVNULL, env=env, start_new_session=True)
        if interrupted is not None:
            raise InterruptedError(f"attached run interrupted by signal {interrupted}")
        code = child.wait(timeout=240)
        require(code == 0, f"attached wendy run terminated with status {code}")
    finally:
        for sig in signals:
            signal.signal(sig, signal.SIG_IGN)
        try:
            if child is not None:
                try:
                    os.killpg(child.pid, signal.SIGKILL)
                except ProcessLookupError:
                    pass  # The CLI and all descendants have already exited.
                child.wait()
        finally:
            for sig, handler in previous.items():
                signal.signal(sig, handler)


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("action", choices=("prepare", "run", "service-exits", "cleanup"))
    parser.add_argument("fixture", choices=("python-resources", "python-multiservice-resources"))
    parser.add_argument("app")
    parser.add_argument("device")
    parser.add_argument("--managed", action="store_true")
    args = parser.parse_args()
    require(re.fullmatch(r"e2e-res-[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}", args.app),
            "invalid resource fixture identity")
    work = Path.cwd() / args.app
    project = work / "project"
    env = dict(os.environ, WENDY_RUN_NO_CLOUD_FALLBACK="1", NO_COLOR="1")
    owner = [args.app, args.fixture, args.device, args.managed]
    if args.managed:
        require(args.device == "127.0.0.1:50051", "expected managed loopback selector")
        env.update(DOCKER_HOST="unix:///run/docker.sock", DOCKER_CONFIG=str(work / "docker"),
                   XDG_CACHE_HOME=str(work / "cache"), WENDY_BUILDX_BUILDER=args.app)
        # Bind later operations to the same private namespace and sockets. A
        # separate invocation or a daemon replacement must not inherit ownership.
        owner.append(os.readlink("/proc/self/ns/mnt"))
        for path in ("/run/docker.sock", "/run/containerd/containerd.sock"):
            stat = os.stat(path)
            owner.append([stat.st_dev, stat.st_ino])
    receipt = work / "owner.json"
    if args.action != "prepare":
        require(json.loads(receipt.read_text()) == owner, "fixture ownership changed")
    multi = args.fixture == "python-multiservice-resources"
    if args.action == "prepare":
        work.mkdir(mode=0o700)  # Exclusive creation. A collision never arms cleanup.
        try:
            if args.managed:
                private_runtime(env)
                check_resources(args.app, multi, env, cleanup=False)
            shutil.copytree(FIXTURES / args.fixture, project)
            path = project / "wendy.json"
            manifest = json.loads(path.read_text())
            require(manifest["appId"] == "sh.wendy.ci." + args.fixture, "unexpected source fixture")
            manifest["appId"] = args.app
            path.write_text(json.dumps(manifest, indent=2) + "\n")
            receipt.write_text(json.dumps(owner))
        except BaseException:
            shutil.rmtree(work)
            raise
    elif args.action == "service-exits":
        require(args.managed and multi, "service exit inspection requires a managed group")
        check_service_exits(args.app)
    elif args.action == "run":
        attached_run(project, args.device, env, args.managed)
    else:
        try:
            if args.managed:
                check_resources(args.app, multi, env, cleanup=True)
        finally:
            shutil.rmtree(work)


if __name__ == "__main__":
    main()
