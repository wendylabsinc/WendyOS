"""Check the private store and remove only this scenario's drained journal metadata."""
import hashlib
import os
from pathlib import Path
import re
import shutil
import socket
import stat
import struct
import sys

def check(run, app, phase):
    if not re.fullmatch(r"e2e-src-[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}", app):
        raise ValueError("invalid fixture app")
    run = Path(run).resolve(strict=True)
    managed = run / "managed-agent"
    pid = int((managed / "pid").read_text())
    root = managed / "config/episodes"
    if root.resolve(strict=True) != root:
        raise ValueError("episode store is redirected")
    env = Path(f"/proc/{pid}/environ").read_bytes().split(b"\0")
    if os.fsencode("WENDY_DATA_DIR=" + str(root)) not in env:
        raise ValueError("Agent uses another episode store")
    # The source builder and the Agent must both use this private runtime.
    with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as client:
        client.connect("/var/run/docker.sock")
        peer, _, _ = struct.unpack("3i", client.getsockopt(socket.SOL_SOCKET, socket.SO_PEERCRED, 12))
        if not Path("/proc/self/ns/mnt").samefile(f"/proc/{peer}/ns/mnt"):
            raise ValueError("Docker daemon belongs to a different mount namespace")
    journal_root = root / ".recordings"
    journal = journal_root / hashlib.sha256(app.encode() + b"\0\0samples").hexdigest()
    sockets = Path("/var/lib/wendy/app-data") / hashlib.sha256(app.encode()).hexdigest()[:32]
    if phase in ("save", "save-complete"):
        archive = run / "recording-exports" / app
        archive.mkdir(parents=True, exist_ok=False)
        # Keep the actual exported files and producer receipts outside the disposable workspace.
        for name in ("first.json", "newest.json", "plain.wdr", "reclaimed.wdr", "after-removal.wdr", "final.wdr"):
            item = Path(app) / name
            if os.path.lexists(item):
                verified_copy(item, archive / name)
            elif phase == "save-complete":
                raise ValueError(f"missing successful export evidence: {item}")
        return
    if os.path.lexists(sockets):
        raise ValueError(f"owned socket directory still present: {sockets}")
    if journal.resolve() != journal or sockets.resolve() != sockets:
        raise ValueError("journal path is redirected")
    if phase == "before":
        if os.path.lexists(journal):
            raise ValueError(f"journal already present: {journal}")
    elif phase in ("drained", "preserve"):
        archive = run / "recording-exports" / app
        if journal.exists():
            retire(journal, archive, drained=phase == "drained")
        elif phase == "drained":
            raise ValueError("missing owned journal after final export")
    elif phase != "removed":
        raise ValueError("unknown store check")
    print(f"{phase} app={app} socket=absent journal={journal.name} exists={journal.exists()}")


def verified_copy(source, destination):
    if not stat.S_ISREG(source.lstat().st_mode):
        raise ValueError(f"unexpected file type: {source}")
    shutil.copyfile(source, destination)
    digest = hashlib.sha256(source.read_bytes()).hexdigest()
    if digest != hashlib.sha256(destination.read_bytes()).hexdigest():
        raise ValueError(f"evidence copy mismatch: {source}")
    print(f"saved {destination.name} sha256={digest}")


def retire(journal, archive, *, drained):
    entries = list(journal.iterdir())
    for item in entries:
        if not stat.S_ISREG(item.lstat().st_mode):
            raise ValueError(f"unexpected journal entry: {item.name}")
        if item.name != "state.json" and (drained or not re.fullmatch(r"[0-9]{20}\.wdr", item.name)):
            raise ValueError(f"unexpected journal file: {item.name}")
    if drained and [item.name for item in entries] != ["state.json"]:
        raise ValueError("expected exactly one drained journal state file")
    # A failed scenario keeps every retained synthetic segment for diagnosis.
    # state.json contains private checkpoint credentials and stays out of evidence.
    for item in entries:
        if item.name != "state.json":
            verified_copy(item, archive / item.name)
    for item in entries:
        item.unlink()
    journal.rmdir()


if __name__ == "__main__":
    check(*sys.argv[1:])
