"""Enter one fresh role PID/mount namespace and execute only its verified binary."""

import ctypes
import json
import os
import resource
import subprocess
import sys
from pathlib import Path

role = sys.argv[1]
assert role in {"server", "client"}
uid = {"server": 45191, "client": 45192}[role]
root = Path(__file__).resolve().parent / role
assert os.getpid() == 1 and os.getuid() == 0
subprocess.run(
    [
        "mount",
        "-t",
        "proc",
        "-o",
        "nosuid,nodev,noexec,hidepid=2,subset=pid",
        "proc",
        root / ("tasks" if role == "server" else "proc"),
    ],
    check=True,
)
if role == "server":
    for name in ["cpuinfo", "meminfo"]:
        target = root / "proc" / name
        subprocess.run(["mount", "--bind", "/proc/" + name, target], check=True)
        subprocess.run(["mount", "-o", "remount,bind,ro,nosuid,nodev,noexec", target], check=True)
os.chroot(root)
os.chdir("/project" if role == "client" else "/home/model")
libc = ctypes.CDLL(None, use_errno=True)


def prctl(op, value):
    if libc.prctl(op, value, 0, 0, 0):
        raise OSError(ctypes.get_errno(), "prctl")


prctl(38, 1)  # PR_SET_NO_NEW_PRIVS
for cap in range(int(sys.argv[2]) + 1):
    prctl(24, cap)  # PR_CAPBSET_DROP
os.setgroups([])
os.setgid(uid)
os.setuid(uid)
resource.setrlimit(resource.RLIMIT_CORE, (0, 0))
resource.setrlimit(resource.RLIMIT_NOFILE, (512, 512))
status = dict(
    line.split(":", 1) for line in Path("/proc/self/status").read_text().splitlines() if ":" in line
)
assert all(int(status[k], 16) == 0 for k in ("CapEff", "CapPrm", "CapBnd", "CapAmb"))
assert int(status["NoNewPrivs"]) == 1 and os.getgroups() == [] and os.getresuid() == (uid, uid, uid)
assert [p.name for p in Path("/proc").iterdir() if p.name.isdecimal()] == ["1"]
assert {p.name for p in Path("/").iterdir()} <= {
    "bin",
    "dev",
    "etc",
    "home",
    "lib",
    "usr",
    "proc",
    "tasks",
    "tmp",
    "project",
    "models",
    "lib64",
}
agent_command = role == "client" and sys.argv[3:4] == ["agent"]
expected_etc = {"hosts", "passwd"}
if agent_command:
    config = Path("/etc/agent.json")
    assert config.is_file() and not config.is_symlink() and not os.access(config, os.W_OK)
    expected_etc.add(config.name)
assert {p.name for p in Path("/etc").iterdir()} == expected_etc
assert {p.name for p in Path("/dev").iterdir()} == {"null", "random", "urandom", "zero"}
assert {p.name for p in Path("/home").iterdir()} == ({"chat"} if role == "client" else {"model"})
for path in [
    "/sys",
    "/run",
    "/var",
    "/source",
    "/root",
    "/home/ai.guest",
    "/proc/kcore",
    "/proc/sys",
    "/dev/sda",
    "/dev/kvm",
    "/proc/2",
]:
    assert not os.path.lexists(path), path
assert not os.access("/project", os.W_OK) and not os.access("/bin", os.W_OK)
workspace_read = role == "client" and sys.argv[4:] == ["read"]
project = Path("/project")
assert not project.is_symlink()
if workspace_read:
    fixture = project / "fixture.txt"
    assert list(project.iterdir()) == [fixture] and fixture.is_file() and not fixture.is_symlink()
    assert fixture.stat().st_uid == 0 and fixture.stat().st_mode & 0o777 == 0o444
else:
    assert not list(project.iterdir())
if role == "client":
    assert not os.path.lexists("/models") and not os.path.lexists("/bin/ollama")
env = {
    "HOME": "/home/chat" if role == "client" else "/home/model",
    "PATH": "/bin",
    "LANG": "C.UTF-8",
    "TMPDIR": "/tmp",
}
if role == "server":
    metadata = Path("/models/manifests-v2")
    assert metadata.stat().st_uid == uid and metadata.stat().st_mode & 0o777 == 0o700
    assert metadata.is_mount() and os.access(metadata, os.W_OK) and not list(metadata.iterdir())
    for sealed in [
        Path("/models"),
        Path("/models/blobs"),
        *Path("/models/blobs").iterdir(),
        Path("/models/manifests"),
        *Path("/models/manifests").rglob("*"),
    ]:
        assert (
            sealed.stat().st_uid == 0 and not sealed.is_symlink() and not os.access(sealed, os.W_OK)
        )
    env.update(
        OLLAMA_NOPRUNE="1",
        OLLAMA_HOST="127.0.0.1:11434",
        OLLAMA_MODELS="/models",
        OLLAMA_NO_CLOUD="1",
        OLLAMA_NUM_PARALLEL="1",
        OLLAMA_MAX_LOADED_MODELS="1",
        OLLAMA_CONTEXT_LENGTH="32768",
        OLLAMA_KEEP_ALIVE="5m",
        LD_LIBRARY_PATH="/lib/ollama",
    )
    binary = "/bin/ollama"
    args = ["serve"]
elif agent_command:
    assert sys.argv[4] in {"serve", "send", "tasks", "get"}
    env.update(
        WENDY_ANALYTICS="false",
        GOCOVERDIR="/tmp/coverage",
        WENDY_AGENT_TOKEN=os.environ["WENDY_AGENT_TOKEN"],
    )
    binary = "/bin/wendy"
    args = sys.argv[3:]
else:
    env.update(WENDY_ANALYTICS="false", GOCOVERDIR="/tmp/coverage")
    binary = "/bin/wendy"
    args = [
        "chat",
        "--provider",
        "ollama",
        "--model",
        "qwen2.5:0.5b",
        "--base-url",
        "http://127.0.0.1:11434/v1",
        "--profile",
        "developer" if workspace_read else "fleet",
        "--no-memory",
        "--max-tokens",
        "256",
    ]
    if len(sys.argv) == 3:
        assert all(os.isatty(fd) for fd in (0, 1, 2))
        # This operator already declined the optional post-command completion installer.
        config_dir = Path(env["HOME"]) / ".wendy"
        config_dir.mkdir(mode=0o700)
        with (config_dir / "config.json").open("x") as config_file:
            json.dump({"completionPromptDismissed": True}, config_file)
        env.update(TERM="xterm-256color", COLORFGBG="15;0")
    else:
        args.extend(["--json", "--prompt", sys.argv[3]])
print(
    "role-preflight "
    + json.dumps(
        dict(
            role=role,
            uid=uid,
            ns={k: os.readlink("/proc/self/ns/" + k) for k in ["net", "pid", "mnt"]},
            cwd=os.getcwd(),
            caps=status["CapEff"].strip(),
        )
    ),
    file=sys.stderr,
    flush=True,
)
os.execve(binary, [binary, *args], env)
