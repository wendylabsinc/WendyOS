"""Check a Wendy Data download against the independent inspect and CLI receipts."""
import hashlib
import json
from pathlib import Path
import sys


def require(ok, message):
    if not ok:
        raise ValueError(message)


def load(path):
    return json.loads(path.read_bytes())


def verify_download(destination, episode, name, workspace=Path(".")):
    root = workspace / destination
    items = list(root.rglob("*"))
    require(not root.is_symlink() and not any(p.is_symlink() for p in items), "redirected download entry")
    manifest = load(root / "manifest.json")
    require(manifest == load(workspace / "inspected.json"), "inspect and download manifests differ")
    require((manifest["id"], manifest["name"], manifest["state"]) == (episode, name, "complete"),
            "wrong episode identity or state")
    receipt = load(workspace / "download.json")
    require((receipt["episode"], receipt["destination"]) == (episode, str(destination)), "wrong download receipt")
    files = manifest["files"]
    paths = sorted([f["path"] for f in files] + ["manifest.json"])
    require(paths == sorted(receipt["files"]) == sorted(str(p.relative_to(root)) for p in items if p.is_file()),
            "download paths differ")
    for f in files:
        data = (root / f["path"]).read_bytes()
        require(len(data) == f["size"] and hashlib.sha256(data).hexdigest() == f["sha256"], f["path"])
    require(receipt["bytes"] == sum((root / p).stat().st_size for p in paths), "download byte total differs")
    return manifest


if __name__ == "__main__":
    verify_download(Path(sys.argv[1]), sys.argv[2], sys.argv[3])
