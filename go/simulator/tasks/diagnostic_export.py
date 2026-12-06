"""Export only digest-bound diagnostics belonging to a completed local batch."""

import hashlib
import io
import json
from pathlib import Path
import re
import tarfile


# Match the bounded collector's total uncompressed archive limit. A completed
# 90-case evaluation can exceed 512 MiB while every trace remains below 64 MiB.
MAX_BATCH_BYTES = 1024 * 1024 * 1024
MAX_FILE_BYTES = 64 * 1024 * 1024


def inventory(batch):
    batch = Path(batch).resolve()
    state = json.loads((batch / "supervisor.json").read_text())
    if not state.get("worlds_stopped"):
        raise ValueError("Diagnostics are available after the simulation worlds stop")
    files, seen = [], set()
    for line in (batch / "matrix/combined-results.jsonl").read_text().splitlines():
        if not line.strip():
            continue
        row = json.loads(line)
        result = row["result"]
        for field in ("trajectory_traces", "paired_cloud_artifacts"):
            for entry in result.get(field, []):
                source = Path(entry["path"])
                if not source.is_absolute():
                    source = batch / source
                relative = source.relative_to(batch)
                if not re.fullmatch(r"world-[0-3]", relative.parts[0]):
                    raise ValueError("Diagnostic file is outside this batch's worlds")
                current = batch
                for part in relative.parts:
                    if part in (".", ".."):
                        raise ValueError("Invalid diagnostic path")
                    current /= part
                    if current.is_symlink():
                        raise ValueError("Diagnostic symlinks are not exported")
                if source.resolve() != source or not source.is_file():
                    raise ValueError("Invalid diagnostic file")
                name = relative.as_posix()
                if name in seen:
                    raise ValueError("Duplicate diagnostic file")
                seen.add(name)
                size = source.stat().st_size
                if size != entry["bytes"] or size > MAX_FILE_BYTES:
                    raise ValueError("Diagnostic size differs from the episode record")
                with source.open("rb") as stream:
                    hasher = hashlib.sha256()
                    for chunk in iter(lambda: stream.read(1024 * 1024), b""):
                        hasher.update(chunk)
                    digest = hasher.hexdigest()
                if digest != entry["sha256"]:
                    raise ValueError("Diagnostic digest differs from the episode record")
                files.append({"path": name, "sha256": digest, "bytes": size,
                              "episode_id": result["id"], "case_id": row["case"]["case_id"],
                              "kind": field})
                if len(files) > 1024 or sum(f["bytes"] for f in files) > MAX_BATCH_BYTES:
                    raise ValueError("Batch diagnostics exceed export bounds")
    return {"schema": "wendy.simulation-diagnostics.v1", "batch_id": batch.name,
            "files": files}


def write_archive(batch, output, manifest):
    """The caller validates inventory before writing the HTTP response."""
    with tarfile.open(fileobj=output, mode="w|gz") as archive:
        payload = (json.dumps(manifest, sort_keys=True) + "\n").encode()
        info = tarfile.TarInfo("manifest.json")
        info.size = len(payload)
        info.mode = 0o600
        archive.addfile(info, io.BytesIO(payload))
        for entry in manifest["files"]:
            source = Path(batch) / entry["path"]
            info = tarfile.TarInfo(entry["path"])
            info.size = entry["bytes"]
            info.mode = 0o600
            with source.open("rb") as stream:
                archive.addfile(info, stream)
