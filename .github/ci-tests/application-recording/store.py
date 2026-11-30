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
    if phase in ("save", "save-complete", "save-episode", "save-episode-complete"):
        archive = run / "recording-exports" / app
        archive.mkdir(parents=True, exist_ok=False)
        # Keep the actual exported files and producer receipts outside the disposable workspace.
        if phase.startswith("save-episode"):
            save_episode(Path(app), archive, complete=phase == "save-episode-complete")
            return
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
    elif phase in ("drained", "retained", "preserve"):
        archive = run / "recording-exports" / app
        if journal.exists():
            retire(journal, archive, drained=phase == "drained", retained=phase == "retained")
        elif phase != "preserve":
            raise ValueError("missing owned journal after final export")
    elif phase != "removed":
        raise ValueError("unknown store check")
    print(f"{phase} app={app} socket=absent journal={journal.name} exists={journal.exists()}")


def save_episode(work, archive, *, complete):
    files = {"campaign.yaml", "first.json", "newest.json", "inspected.json", "download.json",
             "complete/manifest.json", "complete/records.wdr", "complete/telemetry.jsonl"}
    download = work / "complete"
    if os.path.lexists(download):
        if not stat.S_ISDIR(download.lstat().st_mode):
            raise ValueError("unexpected episode download path")
        for item in download.rglob("*"):
            if item.is_symlink():
                raise ValueError(f"unexpected link in download: {item}")
            if not item.is_dir():
                files.add(str(item.relative_to(work)))
    for name in sorted(files):
        source = work / name
        if os.path.lexists(source):
            destination = archive / name
            destination.parent.mkdir(parents=True, exist_ok=True)
            verified_copy(source, destination)
        elif complete:
            raise ValueError(f"missing verified episode evidence: {source}")


def verified_copy(source, destination):
    if not stat.S_ISREG(source.lstat().st_mode):
        raise ValueError(f"unexpected file type: {source}")
    shutil.copyfile(source, destination)
    digest = hashlib.sha256(source.read_bytes()).hexdigest()
    if digest != hashlib.sha256(destination.read_bytes()).hexdigest():
        raise ValueError(f"evidence copy mismatch: {source}")
    print(f"saved {destination.name} sha256={digest}")


def retire(journal, archive, *, drained, retained=False):
    entries = list(journal.iterdir())
    for item in entries:
        if not stat.S_ISREG(item.lstat().st_mode):
            raise ValueError(f"unexpected journal entry: {item.name}")
        if item.name != "state.json" and (drained or not re.fullmatch(r"[0-9]{20}\.wdr", item.name)):
            raise ValueError(f"unexpected journal file: {item.name}")
    if drained and [item.name for item in entries] != ["state.json"]:
        raise ValueError("expected exactly one drained journal state file")
    if retained and not any(item.suffix == ".wdr" and item.stat().st_size > 0 for item in entries):
        raise ValueError("missing retained application records after episode capture")
    # Preserve every retained synthetic segment before retiring the private store.
    # state.json contains private checkpoint credentials and stays out of evidence.
    for item in entries:
        if item.name != "state.json":
            verified_copy(item, archive / item.name)
    for item in entries:
        item.unlink()
    journal.rmdir()


if __name__ == "__main__":
    check(*sys.argv[1:])
