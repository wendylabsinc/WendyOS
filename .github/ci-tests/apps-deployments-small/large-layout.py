"""Add a genuine incompressible OCI layer to the small HTTP fixture.

This creates a new local layout; it never changes the supplied base or contacts
Cloud, Docker or a device. All descriptor sizes and SHA-256 digests are checked.
"""
import argparse
import gzip
import hashlib
import io
import json
import os
from pathlib import Path
import shutil
import tarfile
import tempfile


def digest(data):
    return "sha256:" + hashlib.sha256(data).hexdigest()


def build_layout(base_layout, root, padding_mib):
    shutil.copytree(base_layout, root)  # refuses an existing output
    blobs = root / "blobs/sha256"
    index = json.loads((root / "index.json").read_text())
    if len(index["manifests"]) != 1:
        raise ValueError("a single-platform base layout is required")

    def read(descriptor):
        data = (blobs / descriptor["digest"].split(":")[1]).read_bytes()
        if len(data) != descriptor["size"] or digest(data) != descriptor["digest"]:
            raise ValueError("base OCI descriptor mismatch")
        return data

    def store(data, media):
        value = digest(data)
        (blobs / value.split(":")[1]).write_bytes(data)
        return {"mediaType": media, "digest": value, "size": len(data)}

    manifest = json.loads(read(index["manifests"][0]))
    config = json.loads(read(manifest["config"]))
    if not manifest["layers"]:
        raise ValueError("the scratch HTTP filesystem is required")
    base_layers = [read(layer) for layer in manifest["layers"]]
    if config["architecture"] != "arm64" or config["os"] != "linux":
        raise ValueError("the base must be the genuine ARM64 HTTP fixture")
    payload = os.urandom(padding_mib * 1024 * 1024)
    stream = io.BytesIO()
    with tarfile.open(fileobj=stream, mode="w") as archive:
        # Preserve the real scratch HTTP filesystem in the same single layer.
        # This makes >30s bulk progress attributable to one PutBlob stream,
        # rather than the sum of several shorter layer uploads on one socket.
        entries = {}
        for base_bytes in base_layers:
            with tarfile.open(fileobj=io.BytesIO(base_bytes), mode="r:*") as base:
                for member in base:
                    if "/.wh." in member.name or member.name.startswith(".wh."):
                        raise ValueError("scratch base must not require whiteout processing")
                    entries[member.name] = (member, base.extractfile(member).read()
                                            if member.isfile() else None)
        for member, content in entries.values():
            archive.addfile(member, io.BytesIO(content) if content is not None else None)
        entry = tarfile.TarInfo("app/e2e-upload-padding.bin")
        entry.mode = 0o444
        entry.size = len(payload)
        archive.addfile(entry, io.BytesIO(payload))
    raw = stream.getvalue()
    layer = store(gzip.compress(raw, compresslevel=1, mtime=0),
                  "application/vnd.oci.image.layer.v1.tar+gzip")
    manifest["layers"] = [layer]
    config["rootfs"]["diff_ids"] = [digest(raw)]
    config["history"] = [{"created_by": "E2E upload duration fixture"}]
    encode = lambda value: json.dumps(value, separators=(",", ":")).encode()
    manifest["config"] = store(encode(config), "application/vnd.oci.image.config.v1+json")
    previous = index["manifests"][0]
    index["manifests"][0] = previous | store(encode(manifest), previous["mediaType"])
    (root / "index.json").write_bytes(encode(index))
    return {"manifest": index["manifests"][0], "largeLayer": layer,
            "paddingBytes": len(payload)}



def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--base-layout", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--padding-mib", type=int, default=48)
    args = parser.parse_args()
    if not 32 <= args.padding_mib <= 256:
        parser.error("padding must be 32–256 MiB")
    final = args.output.resolve()
    if final.exists():
        parser.error("output must be a new owned path")
    with tempfile.TemporaryDirectory(prefix=".e2e-large-", dir=final.parent) as temp:
        staged = Path(temp) / "layout"
        result = build_layout(args.base_layout, staged, args.padding_mib)
        if final.exists():
            raise FileExistsError("output appeared during preparation")
        staged.rename(final)
    print(json.dumps({"layout": str(final), **result}, indent=2))


if __name__ == "__main__":
    main()
