"""Prepare and run legacy resource programs on the physical-target path."""
import argparse
import ipaddress
import json
import os
from pathlib import Path
import re
import shutil
import signal
import socket
import subprocess

FIXTURES = Path(__file__).resolve().parents[2] / ".github/ci-tests"


def require(condition, message):
    if not condition:
        raise ValueError(message)


def physical_addresses(device):
    # Resolve on the CLI host. Reject mixed DNS answers, mapped IPv4 and
    # noncanonical numeric loopback spellings accepted by the system resolver.
    host = device
    if device.startswith("["):
        match = re.fullmatch(r"\[([^\]]+)\](?::([0-9]+))?", device)
        require(match is not None, "invalid bracketed device address")
        host = match[1]
        if match[2]:
            require(0 < int(match[2]) <= 65535, "invalid device port")
    elif device.count(":") == 1:
        host, port = device.split(":")
        require(port.isdecimal() and 0 < int(port) <= 65535, "invalid device port")
    require(host and host.lower().rstrip(".").split(".")[-1] != "localhost",
            "loopback requires the managed fixture")
    results = socket.getaddrinfo(host, None, type=socket.SOCK_STREAM)
    addresses = set()
    for _, _, _, _, address in results:
        ip = ipaddress.ip_address(address[0].split("%")[0])
        ip = getattr(ip, "ipv4_mapped", None) or ip
        require(not ip.is_loopback and not ip.is_unspecified, "loopback requires the managed fixture")
        addresses.add(str(ip))
    require(addresses, "no physical device address")
    return sorted(addresses)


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


def attached_run(project, device, env):
    args = ["wendy", "run", "--device", device, "--prefix", str(project), "--no-restart", "--skip-cloud-registration"]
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
            raise SystemExit(128 + signum)

    signals = (signal.SIGTERM, signal.SIGINT, signal.SIGHUP)
    previous = {sig: signal.signal(sig, interrupt) for sig in signals}
    try:
        child = subprocess.Popen(args, stdin=subprocess.DEVNULL, env=env, start_new_session=True)
        if interrupted is not None:
            raise SystemExit(128 + interrupted)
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


def claim_directory(work, receipt, owner):
    previous = None
    if os.name == "posix":
        previous = signal.pthread_sigmask(signal.SIG_BLOCK, (signal.SIGTERM, signal.SIGINT, signal.SIGHUP))
    try:
        work.mkdir(mode=0o700)
        try:
            receipt.write_text(json.dumps(owner))
        except BaseException:
            shutil.rmtree(work)
            raise
    finally:
        if previous is not None:
            signal.pthread_sigmask(signal.SIG_SETMASK, previous)


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("action", choices=("target", "prepare", "authorize", "run", "remove", "cleanup", "release"))
    parser.add_argument("fixture", choices=("python-resources", "python-multiservice-resources"))
    parser.add_argument("app")
    parser.add_argument("device")
    parser.add_argument("--owner", required=True)
    args = parser.parse_args()
    require(not os.environ.get("WENDY_AGENT_SOCKET"), "unset the CLI host socket override")
    require(re.fullmatch(r"e2e-res-[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}", args.app),
            "invalid resource fixture identity")
    require(re.fullmatch(r"[0-9a-f]{32}", args.owner), "invalid acquisition token")
    work = Path.cwd() / args.app
    project = work / "project"
    env = dict(os.environ, WENDY_RUN_NO_CLOUD_FALLBACK="1", NO_COLOR="1")
    owner = [args.app, args.fixture, args.device, False, physical_addresses(args.device)]
    if args.action == "target":
        return
    receipt = work / "owner.json"
    if args.action != "prepare":
        if args.action == "authorize" and (work.is_symlink() or not receipt.is_file()):
            print("unclaimed")
            return
        require(not work.is_symlink() and not receipt.is_symlink(), "unexpected fixture symlink")
        recorded = json.loads(receipt.read_text())
        if args.action == "authorize" and recorded.get("token") != args.owner:
            print("unclaimed")
            return
        require(recorded == {"token": args.owner, "target": owner}, "fixture ownership changed")
        if args.action == "authorize":
            print("owned")
            return
    if args.action == "prepare":
        claim_directory(work, receipt, {"token": args.owner, "target": owner})
        shutil.copytree(FIXTURES / args.fixture, project)
        path = project / "wendy.json"
        manifest = json.loads(path.read_text())
        require(manifest["appId"] == "sh.wendy.ci." + args.fixture, "unexpected source fixture")
        manifest["appId"] = args.app
        path.write_text(json.dumps(manifest, indent=2) + "\n")
    elif args.action == "run":
        attached_run(project, args.device, env)
    elif args.action == "remove":
        command = ["wendy", "--json", "--device", args.device, "device", "apps", "remove",
                   args.app, "--force", "--cleanup"]
        print("Running", command, flush=True)
        subprocess.run(command, env=env, check=True, timeout=30)
    elif args.action == "release":
        shutil.rmtree(work)


if __name__ == "__main__":
    main()
