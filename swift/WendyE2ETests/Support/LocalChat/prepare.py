"""Populate owned role roots from sealed payload and just the ELF dependency closure."""

import hashlib
import os
import shutil
import stat
import subprocess
import sys
import tarfile
import tempfile
from pathlib import Path

base, payload, binary = map(Path, sys.argv[1:])
server = base / "server"
client = base / "client"
for root, home, uid in [(server, "model", 45191), (client, "chat", 45192)]:
    root.mkdir(mode=0o755)
    for path in ["bin", "dev", "etc", "home", "lib", "proc", "project", "tmp", "home/" + home]:
        (root / path).mkdir(mode=0o755)
    for path in ["tmp", "home/" + home]:
        os.chown(root / path, uid, uid)
        (root / path).chmod(0o700)
    for name, minor in [("null", 3), ("zero", 5), ("random", 8), ("urandom", 9)]:
        p = root / "dev" / name
        os.mknod(p, stat.S_IFCHR | 0o666, os.makedev(1, minor))
        p.chmod(0o666)
    (root / "etc/hosts").write_text("127.0.0.1 localhost\n")
    (root / "etc/passwd").write_text(f"{home}:x:{uid}:{uid}::{'/home/' + home}:/bin/false\n")
# Ollama reads Linux capacity metadata. Keep the process table namespace-local
# and expose only these two additional kernel data files in the server view.
(server / "tasks").mkdir()
for name in ["self", "thread-self", "1"]:
    (server / "proc" / name).symlink_to("/tasks/" + name)
for name in ["cpuinfo", "meminfo"]:
    (server / "proc" / name).touch()
with payload.open("rb") as source, tempfile.TemporaryFile(dir=base) as sealed:
    if os.fstat(source.fileno()).st_size != 463257600:
        raise ValueError("unexpected CPU payload size")
    digest = hashlib.sha256()
    remaining = 463257600
    while remaining:
        chunk = source.read(min(1 << 20, remaining))
        if not chunk:
            raise EOFError("truncated CPU payload")
        digest.update(chunk)
        sealed.write(chunk)
        remaining -= len(chunk)
    if (
        source.read(1)
        or digest.hexdigest() != "b939da40455b5a12d33edb899fc964e287fe7bf655bd85867af7a16c192ea0f1"
    ):
        raise ValueError("unexpected Ollama/Qwen CPU payload")
    sealed.seek(0)
    with tarfile.open(fileobj=sealed) as tar:
        tar.extractall(server, filter="data")
# Ollama v0.40.13 enumerates both metadata roots, even for legacy manifests.
(server / "models/manifests-v2").mkdir()
shutil.copyfile(binary, client / "bin/wendy")
(client / "bin/wendy").chmod(0o555)
for root, files in [
    (server, [server / "bin/ollama", *(server / "lib/ollama").glob("*")]),
    (client, [client / "bin/wendy"]),
]:
    libs = set()
    for path in files:
        if path.is_symlink():
            continue
        with path.open("rb") as fd:
            if fd.read(4) != b"\x7fELF":
                continue
        result = subprocess.run(
            ["ldd", str(path)],
            capture_output=True,
            text=True,
            env={
                "PATH": "/usr/bin:/bin",
                "LC_ALL": "C",
                "LD_LIBRARY_PATH": str(root / "lib/ollama"),
            },
        )
        if result.returncode and "not a dynamic executable" in result.stdout + result.stderr:
            continue
        result.check_returncode()
        for line in result.stdout.splitlines():
            names = line.strip().split()
            if not names or names[0].startswith("linux-vdso"):
                continue
            source = Path(names[2] if len(names) > 2 and names[1] == "=>" else names[0])
            if source.is_relative_to(root):
                continue
            if not source.is_absolute() or not source.resolve(strict=True).is_relative_to(
                "/usr/lib"
            ):
                raise ValueError(f"unresolved or unexpected dependency {line!r}")
            libs.add(source)
    for source in sorted(libs):
        dst = root / source.relative_to("/")
        dst.parent.mkdir(parents=True, exist_ok=True)
        shutil.copyfile(source, dst)
        dst.chmod(0o555)
        print(root.name, source, flush=True)
    # umask is private on the outer attempt. Roles need search access inside their own roots.
    for p in [root, *root.rglob("*")]:
        if p.is_symlink() or p.stat().st_uid:
            continue
        if p.is_dir():
            p.chmod(0o555)
        elif p.is_file():
            p.chmod(0o555 if p.stat().st_mode & 0o111 else 0o444)
