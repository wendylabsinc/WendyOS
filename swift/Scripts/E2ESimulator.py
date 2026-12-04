"""Linux observations for the released generic simulator Swift E2E scenario."""

import contextlib
import fcntl
import hashlib
import json
import os
from pathlib import Path
import platform
import re
import select
import shutil
import signal
import socket
import stat
import struct
import subprocess
import sys

IMAGE_SHA = "f4237e58fbded13f661d9c053680ef3622fc0525a7f9fb76df13bb9354e3d762"
RAW_SHA = "317f917e3975216a5e0850d656061a5bb02b339da1557a0b8680363206a430ff"
RAW_SIZE = 7383041024
PORT = 25151


def digest(path, limit=None):
    h = hashlib.sha256()
    with path.open("rb") as stream:
        while limit is None or limit > 0:
            chunk = stream.read(min(4 << 20, limit) if limit is not None else 4 << 20)
            if not chunk:
                if limit:
                    raise ValueError(f"short file: {path}")
                break
            h.update(chunk)
            if limit is not None:
                limit -= len(chunk)
    return h.hexdigest()


def data_needs_recovery(disk):
    # Partition 5 ("data") in the SHA-pinned GPT image starts at this sector.
    # Guest growth extends its end. Observe only the primary ext4 superblock.
    with disk.open("rb") as stream:
        stream.seek(13_371_392 * 512 + 1024)
        block = stream.read(1024)
    assert struct.unpack_from("<H", block, 0x38)[0] == 0xEF53
    compat, incompat = struct.unpack_from("<II", block, 0x5C)
    assert compat & 0x4, "expected the release's journaled data filesystem"
    return bool(incompat & 0x4)  # EXT4_FEATURE_INCOMPAT_RECOVER


def ports_free():
    low, high = map(int, Path("/proc/sys/net/ipv4/ip_local_port_range").read_text().split())
    with contextlib.ExitStack() as stack:
        for port in (PORT, PORT + 1):
            assert not low <= port <= high, f"forward {port} in ephemeral range"
            sock = stack.enter_context(socket.socket())
            sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
            sock.bind(("", port))
            sock.listen()


def info_identity(info):
    assert info["deviceType"] == "vm-arm64" and info["cpuArchitecture"] == "arm64", info
    assert info["os"].lower() == "wendyos" and info["osVersion"] == "WendyOS-0.21.0", info
    assert isinstance(info["version"], str) and info["version"].strip(), info
    return (info["deviceType"], info["cpuArchitecture"], info["osVersion"], info["version"])


class Simulator:
    def __init__(self, name):
        if not re.fullmatch(r"e2e-[0-9a-f]{8}-[0-9a-f]{3}", name):
            raise ValueError("invalid scenario name")
        self.name = name
        self.root = Path("/tmp") / name  # QMP needs a short absolute socket path.
        self.config = self.root / "config"
        self.vm = self.config / "vms" / name
        self.disk = self.vm / "disk.img"
        self.cache = self.root / "cache/wendy/os-images" / f"vm-sha256-{IMAGE_SHA}.image"
        self.marker = self.root / "scenario-owner"
        self.receipt = self.root / "qemu-process.json"
        self.unrelated = self.vm.parent / "notes.txt"

    def prepare(self):
        assert platform.system() == "Linux" and platform.machine() == "aarch64" and os.getuid() != 0
        assert os.environ["WENDY_E2E_SIMULATOR"] == "true"
        ports_free()
        assert shutil.disk_usage(self.root.parent).free >= 10 << 30, "need 10 GiB free for VM"
        assert (
            int(re.search(r"^MemAvailable:\s+(\d+) kB", Path("/proc/meminfo").read_text(), re.M)[1])
            >= 6 << 20
        )
        assert Path("/usr/share/AAVMF/AAVMF_CODE.fd").stat().st_size == 64 << 20
        assert shutil.which("qemu-system-aarch64")
        self.root.mkdir(mode=0o700)
        self.marker.write_text(str(Path.cwd()))
        self.vm.parent.mkdir(parents=True)
        self.unrelated.write_text(self.name)
        self.cache.parent.mkdir(parents=True)
        shutil.copyfile(os.environ["WENDY_E2E_SIMULATOR_IMAGE"], self.cache)
        assert digest(self.cache) == IMAGE_SHA, "incorrect staged release"

    def run(self, *args, codes=(0,), timeout=30):
        binary = Path(os.environ["WENDY_E2E_CLI_BIN_DIR"]) / "wendy"
        assert binary.is_absolute() and os.path.samefile(binary, shutil.which("wendy"))
        env = {k: os.environ[k] for k in ("PATH", "GOCOVERDIR") if k in os.environ}
        env.update(
            HOME=str(self.root),
            WENDY_CONFIG_DIR=str(self.config),
            XDG_CACHE_HOME=str(self.root / "cache"),
            WENDY_NO_UPDATE_CHECK="1",
            WENDY_ANALYTICS="false",
            WENDY_RUN_NO_CLOUD_FALLBACK="1",
            WENDY_SECRET_STORE="file",
            CI="1",
            NO_COLOR="1",
        )
        print("+ wendy", *args, flush=True)
        # A runner deadline may interrupt the shell before Swift records its output.
        with Path("simulator-commands.jsonl").open("a") as journal:
            print(json.dumps({"args": args}), file=journal)
        result = subprocess.run(
            [binary, *args],
            stdin=subprocess.DEVNULL,
            capture_output=True,
            text=True,
            env=env,
            timeout=timeout,
            cwd=self.root,
        )
        print(result.stdout, result.stderr, f"[exit {result.returncode}]", sep="\n", flush=True)
        assert result.returncode in codes, (args, result.returncode)
        return result

    def inventory(self, state, pid=None):
        rows = json.loads(self.run("vm", "list", "--json").stdout)
        if state is None:
            assert rows == [], rows
            return
        [entry] = rows
        assert (entry["name"], entry["version"], entry["source"], entry["arch"]) == (
            self.name,
            "0.21.0",
            "release",
            "arm64",
        )
        assert entry["state"] == state and entry.get("pid") == pid, entry
        assert entry.get("address") == (f"127.0.0.1:{PORT}" if pid else None), entry

    def identity(self):
        meta = json.loads((self.vm / "meta.json").read_text())
        assert (meta["name"], meta["imageSource"], meta["imageVersion"], meta["arch"]) == (
            self.name,
            "release",
            "0.21.0",
            "arm64",
        )
        mac = bytes.fromhex(meta["mac"].replace(":", ""))
        assert len(mac) == 6 and mac[0] & 3 == 2 and meta["createdAt"]
        assert json.loads((self.vm / "guest-arch.json").read_text())["arch"] == "arm64"
        disk = self.disk.stat()
        assert disk.st_size == meta["diskBytes"] == 16 << 30 and stat.S_IMODE(disk.st_mode) == 0o600
        assert (self.vm / "efivars.fd").stat().st_size == 64 << 20
        return (meta["mac"], meta["createdAt"], disk.st_dev, disk.st_ino)

    def emulator_pids(self):
        # Look for our exact disk argument, also catching a second unrecorded emulator.
        drive = os.fsencode(f"file={self.disk},if=none,format=raw,id=hd0")
        matches = []
        for path in Path("/proc").glob("[0-9]*/cmdline"):
            try:
                if path.parent.stat().st_uid != os.getuid():
                    continue
                if drive in path.read_bytes().split(b"\0"):
                    matches.append(int(path.parent.name))
            except (FileNotFoundError, ProcessLookupError):
                continue
        return sorted(matches)

    def process(self, pid):
        # Acquire the handle first. A PID reused during validation cannot redirect a signal.
        fd = os.pidfd_open(pid)
        try:
            proc = Path("/proc") / str(pid)
            start = (proc / "stat").read_text().rsplit(")", 1)[1].split()[19]
            args = (proc / "cmdline").read_bytes().decode().rstrip("\0").split("\0")
            assert proc.stat().st_uid == os.getuid() and os.path.samefile(
                proc / "exe", shutil.which("qemu-system-aarch64")
            )
            assert args[args.index("-name") + 1] == self.name
            assert f"file={self.disk},if=none,format=raw,id=hd0" in args
            mac = json.loads((self.vm / "meta.json").read_text())["mac"]
            assert f"virtio-net-pci,netdev=net0,mac={mac}" in args
            assert not select.select([fd], [], [], 0)[0], "emulator exited"
            return fd, (pid, start)
        except BaseException:
            os.close(fd)
            raise

    def locked(self):
        with (self.vm / "run.lock").open("rb") as lock:
            try:
                fcntl.flock(lock, fcntl.LOCK_SH | fcntl.LOCK_NB)
            except BlockingIOError:
                return True
            return False

    def lifecycle(self):
        create = ["vm", "create", self.name, "--profile", "generic", "--arch", "arm64"]
        create += ["--version", "0.21.0", "--disk", "16"]
        start = ["vm", "start", self.name, "--net", "user", "--port", str(PORT)]
        start += ["--memory", "4096", "--cpus", "4", "--detach"]
        self.run(*create, timeout=180)
        saved = self.identity()
        self.inventory("stopped")
        meta = (self.vm / "meta.json").read_bytes()
        modified = self.disk.stat().st_ctime_ns
        duplicate = self.run(*create, codes=(1,))
        assert "already exists" in duplicate.stderr and self.name in duplicate.stderr
        assert self.disk.stat().st_ctime_ns == modified and (self.vm / "meta.json").read_bytes() == meta
        assert self.identity() == saved and digest(self.disk, RAW_SIZE) == RAW_SHA, (
            "created disk differs from pinned image"
        )

        self.boots()
        self.run("vm", "rm", self.name)
        self.inventory(None)
        assert not self.vm.exists() and self.unrelated.read_text() == self.name
        assert digest(self.cache) == IMAGE_SHA

    def boots(self):
        saved = self.identity()
        assert digest(self.disk, RAW_SIZE) == RAW_SHA, "created disk differs from pinned image"
        start = ["vm", "start", self.name, "--net", "user", "--port", str(PORT)]
        start += ["--memory", "4096", "--cpus", "4", "--detach"]
        first_process = first_agent = None
        for boot in range(2):
            self.run(*start)
            state = json.loads((self.vm / "state.json").read_text())
            pid = state["pid"]
            fd, owner = self.process(pid)
            try:
                self.receipt.write_text(json.dumps(owner))
                print("owned QEMU (PID, proc start)", owner, flush=True)
                assert self.locked() and (self.vm / "qmp.sock").is_socket()
                assert state["mac"] == saved[0] and state["agentPort"] == PORT and state["netMode"] == "user"
                self.inventory("running", pid)
                info = self.run("--device", "vm:" + self.name, "device", "info", "--json", timeout=325)
                agent = info_identity(json.loads(info.stdout))
                if boot == 0:
                    first_process, first_agent = owner, agent
                    repeated = self.run(*start, codes=(0, 1))
                    assert "already running" in (repeated.stdout + repeated.stderr)
                    refused = self.run("vm", "rm", self.name, codes=(1,))
                    assert self.name in refused.stderr and "is running" in refused.stderr
                    self.inventory("running", pid)
                else:
                    assert owner != first_process and agent == first_agent
                assert self.emulator_pids() == [pid]
                assert not select.select([fd], [], [], 0)[0] and self.identity() == saved
                assert data_needs_recovery(self.disk), "guest data journal was not active"
                stopped = self.run("vm", "stop", self.name, timeout=315)
                assert "Stopped VM" in stopped.stdout
                assert select.select([fd], [], [], 2)[0], "original QEMU still running"
            finally:
                os.close(fd)
            assert not self.locked() and not self.emulator_pids() and self.identity() == saved
            assert not data_needs_recovery(self.disk), "guest data journal still needs replay after stop"
            self.receipt.unlink()
            ports_free()
            self.inventory("stopped")
            if boot == 0:
                self.run("vm", "stop", self.name)
                assert self.identity() == saved

    def cleanup(self):
        if not self.root.exists():
            return
        assert self.root.lstat().st_uid == os.getuid() and not self.root.is_symlink()
        assert self.marker.read_text() == str(Path.cwd()), "not this scenario's directory"
        for pid in self.emulator_pids():
            fd, owner = self.process(pid)
            try:
                if self.receipt.exists():
                    assert list(owner) == json.loads(self.receipt.read_text()), (
                        "QEMU start time or PID changed"
                    )
                else:
                    # A failed start can spawn before the body captures its pidfd.
                    assert self.locked() and json.loads((self.vm / "state.json").read_text())["pid"] == pid
                print("cleanup of live emulator (PID, proc start)", owner, flush=True)
                signal.pidfd_send_signal(fd, signal.SIGKILL)
                assert select.select([fd], [], [], 5)[0], "emulator survived cleanup"
            finally:
                os.close(fd)
        assert not self.emulator_pids()
        assert not (self.vm / "run.lock").exists() or not self.locked()
        for log in ("console.log", "console.log.prev"):
            if (self.vm / log).is_file():
                shutil.copyfile(self.vm / log, Path.cwd() / log)
        shutil.rmtree(self.root)
        print("removed owned simulator directory", self.root, flush=True)


if __name__ == "__main__":
    if not __debug__:
        raise RuntimeError("simulator observations require assertions")
    os.umask(0o077)
    sim = Simulator(sys.argv[1])
    {"prepare": sim.prepare, "lifecycle": sim.lifecycle, "boots": sim.boots, "cleanup": sim.cleanup}[sys.argv[2]]()
