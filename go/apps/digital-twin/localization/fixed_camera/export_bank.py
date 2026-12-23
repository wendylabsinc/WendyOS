"""Export rendered RGB and camera poses from the gateway's active House reference bank."""
import argparse
import base64
import hashlib
import io
import json
from pathlib import Path
import subprocess
import uuid
import zipfile


def pack_bank(root):
    active = json.loads((root / "active.json").read_bytes())
    folder = root / uuid.UUID(active["id"]).hex
    raw = (folder / "manifest.json").read_bytes()
    if hashlib.sha256(raw).hexdigest() != active["sha256"]:
        raise ValueError("Reference bank digest mismatch")
    manifest = json.loads(raw)
    if not manifest["report"]["passed"]:
        raise ValueError("Reference bank failed its rendered validation")
    import numpy as np
    out = io.BytesIO()
    rows = []
    with zipfile.ZipFile(out, "w") as archive:
        for view in manifest["views"]:
            index = int(view["index"])
            name = f"view-{index:03d}"
            features = (folder / f"{name}.npz").read_bytes()
            if hashlib.sha256(features).hexdigest() != view["sha256"]:
                raise ValueError(f"Bad reference {name}")
            with np.load(io.BytesIO(features), allow_pickle=False) as data:
                pose = data["transform"].tolist()
            archive.write(folder / f"{name}.jpg", f"{name}.jpg")
            rows.append({"image": name + ".jpg", "world_from_camera": pose})
        meta = {k: manifest[k] for k in ("frame", "floor", "archive_sha256")}
        archive.writestr("labels.json", json.dumps(dict(meta, bank_sha256=active["sha256"], views=rows)))
    return out.getvalue()


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--device", required=True)
    parser.add_argument("--out", type=Path, required=True)
    args = parser.parse_args()
    # Use the same read-only code on the gateway, where the pose matrices live.
    import inspect
    source = ("import base64,hashlib,io,json,uuid,zipfile\nfrom pathlib import Path\n"
              + inspect.getsource(pack_bank)
              + "\nprint(base64.b64encode(pack_bank(Path('/data/gaussian-references'))).decode())")
    result = subprocess.run(["wendy", "--device", args.device, "device", "attach",
                             "dev.wendy.house", "--", "python3", "-c", source],
                            input=b"", capture_output=True, timeout=180, check=True)
    bank = base64.b64decode(result.stdout.strip(), validate=True)
    with zipfile.ZipFile(io.BytesIO(bank)) as archive:
        meta = json.loads(archive.read("labels.json"))
        if archive.testzip() is not None:
            raise ValueError("Incomplete bank transfer")
    args.out.parent.mkdir(parents=True, exist_ok=True)
    with args.out.open("xb") as file:
        file.write(bank)
    print(f"{len(meta['views'])} views · {meta['frame']} · {len(bank):,} bytes")
