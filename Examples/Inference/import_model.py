"""Future Thor-host custody import. Never mounts or modifies the Scout volume."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import platform
import stat

from serve import PINS, verify


def copy_model(source, directory, pin):
    directory.mkdir(parents=True, exist_ok=True)
    target = directory / pin["file"]
    if target.exists() or target.is_symlink():
        verify(target, pin)
        return target
    # Exclusive temporary creation never follows/reuses an existing partial file.
    temporary = directory / (pin["file"] + ".importing")
    created = False
    try:
        with os.fdopen(os.open(source, os.O_RDONLY | os.O_NOFOLLOW), "rb") as src:
            info = os.fstat(src.fileno())
            if not stat.S_ISREG(info.st_mode) or info.st_size != pin["bytes"]:
                raise ValueError("Custody source type/size mismatch")
            digest, copied = hashlib.sha256(), 0
            with temporary.open("xb") as dst:
                created = True
                for block in iter(lambda: src.read(4 * 1024 * 1024), b""):
                    copied += len(block)
                    if copied > pin["bytes"]:
                        raise ValueError("Custody source changed during import")
                    digest.update(block)
                    dst.write(block)
                dst.flush()
                os.fsync(dst.fileno())
            if copied != pin["bytes"] or digest.hexdigest() != pin["sha256"]:
                raise ValueError("Custody source SHA-256 mismatch")
            # Do not overwrite a concurrent import; only link verified bytes.
            os.link(temporary, target)
        return target
    finally:
        # This is our destination partial, never the source or any other model.
        if created:
            temporary.unlink(missing_ok=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--live-import", action="store_true")
    parser.add_argument("--clearance-reference", help="Operator's renewed Thor clearance record")
    args = parser.parse_args()
    if not args.live_import or not args.clearance_reference:
        parser.error("Requires --live-import and --clearance-reference after renewed Thor clearance")
    if platform.system() != "Linux" or platform.machine() not in {"aarch64", "arm64"}:
        parser.error("Run only through the approved Thor-host operator channel; no remote command is issued here")
    pin = PINS["model"]
    target = copy_model(Path(pin["custody_source"]), Path("/var/lib/wendy/volumes/inference-models"), pin)
    print(json.dumps({"status": "imported_or_verified", "path": str(target), "sha256": pin["sha256"], "bytes": pin["bytes"]}))


if __name__ == "__main__":
    main()
