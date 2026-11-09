"""Download one public, pinned model and exec the fixed pilot runtime."""
import hashlib
import json
import os
from pathlib import Path
import tempfile
import urllib.request

ROOT = Path(__file__).resolve().parent
PINS = json.loads((ROOT / "pins.json").read_text())


def verify(path, pin):
    if path.stat().st_size != pin["bytes"]:
        raise ValueError(f"Model size mismatch: {path}")
    digest = hashlib.sha256()
    with path.open("rb") as source:
        for block in iter(lambda: source.read(1024 * 1024), b""):
            digest.update(block)
    if digest.hexdigest() != pin["sha256"]:
        raise ValueError(f"Model SHA-256 mismatch: {path}")


def model(directory, pin):
    directory.mkdir(parents=True, exist_ok=True)
    path = directory / pin["file"]
    if path.exists():
        verify(path, pin)  # A corrupt cache is an error, never silently reused.
        return path
    url = f'https://huggingface.co/{pin["repo"]}/resolve/{pin["revision"]}/{pin["file"]}'
    temporary = directory / (pin["file"] + ".partial")
    try:
        print(f'Downloading {pin["repo"]}@{pin["revision"]}/{pin["file"]}', flush=True)
        with urllib.request.urlopen(url, timeout=120) as source, temporary.open("wb") as dest:
            count = 0
            while block := source.read(1024 * 1024):
                count += len(block)
                if count > pin["bytes"]:
                    raise ValueError("Model download exceeded pinned size")
                dest.write(block)
        verify(temporary, pin)
        temporary.replace(path)
    finally:
        temporary.unlink(missing_ok=True)
    return path


def main():
    # Dedicated disposable pilot key only; never a Wendy/Cloud/admin credential.
    key = os.environ.pop("INFERENCE_API_KEY", "")
    if len(key) < 32 or not key.isascii() or not key.isalnum():
        raise ValueError("INFERENCE_API_KEY must be at least 32 ASCII letters/digits")
    host = os.environ.pop("INFERENCE_HOST", "127.0.0.1")
    if host not in {"127.0.0.1", "192.168.50.251"}:
        raise ValueError("INFERENCE_HOST must be loopback or the pilot Nano LAN address")
    weights = model(Path("/models"), PINS["model"])
    with tempfile.NamedTemporaryFile(mode="w", prefix="inference-key-", delete=False) as f:
        f.write(key + "\n")
        key_path = f.name  # mode 0600, ephemeral container filesystem
    os.execv("/opt/llama/llama-server", [
        "llama-server", "--model", str(weights), "--alias", "qwen3-4b",
        "--host", host, "--port", "18090", "--api-key-file", key_path,
        "--n-gpu-layers", "99", "--ctx-size", "4096", "--parallel", "1",
        "--batch-size", "256", "--ubatch-size", "128", "--threads", "4",
        "--cache-ram", "0", "--fit", "off", "--n-predict", "512",
        "--jinja", "--chat-template-kwargs", '{"enable_thinking":false}',
        "--no-webui", "--slots", "--timeout", "120",
    ])


if __name__ == "__main__":
    main()
