"""Verify the inference-owned model cache, then exec the fixed Thor runtime."""
import hashlib
import json
import os
from pathlib import Path
import stat
import tempfile

ROOT = Path(__file__).resolve().parent
PINS = json.loads((ROOT / "pins.json").read_text())


def verify(path, pin):
    # Refuse symlinks: serving never traverses Scout's state volume.
    with os.fdopen(os.open(path, os.O_RDONLY | os.O_NOFOLLOW), "rb") as source:
        info = os.fstat(source.fileno())
        if not stat.S_ISREG(info.st_mode) or info.st_size != pin["bytes"]:
            raise ValueError(f"Model type/size mismatch: {path}")
        digest = hashlib.sha256()
        for block in iter(lambda: source.read(4 * 1024 * 1024), b""):
            digest.update(block)
    if digest.hexdigest() != pin["sha256"]:
        raise ValueError(f"Model SHA-256 mismatch: {path}")


def model(directory, pin):
    path = directory / pin["file"]
    verify(path, pin)  # Missing or corrupt weights abort; no download/fallback.
    return path


def main():
    key = os.environ.pop("INFERENCE_API_KEY", "")
    if len(key) < 32 or not key.isascii() or not key.isalnum():
        raise ValueError("INFERENCE_API_KEY must be at least 32 ASCII letters/digits")
    print("Verifying the pinned inference-owned model cache", flush=True)
    weights = model(Path("/models"), PINS["model"])
    with tempfile.NamedTemporaryFile(mode="w", prefix="inference-key-", delete=False) as f:
        f.write(key + "\n")
        key_path = f.name  # mode 0600, transient container filesystem
    os.execv(PINS["runtime"]["binary"], [
        "llama-server", "--model", str(weights), "--alias", PINS["model"]["alias"],
        "--host", "127.0.0.1", "--port", "18090", "--api-key-file", key_path,
        "--n-gpu-layers", "99", "--ctx-size", "8192", "--parallel", "1",
        "--batch-size", "512", "--ubatch-size", "256", "--threads", "8",
        "--n-predict", "1024", "--cache-ram", "0", "--no-context-shift", "--jinja", "--no-webui", "--slots", "--timeout", "120",
    ])


if __name__ == "__main__":
    main()
