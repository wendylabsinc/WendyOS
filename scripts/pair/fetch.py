"""Fetch the official, checksum-pinned PAIR ARM64 services (build time only)."""
import hashlib
import io
from pathlib import Path
import sys
import urllib.request
import zipfile

RELEASE = "https://github.com/NVIDIA/Personal-AI-Router/releases/download/v1.0.0/"
BUNDLE_SHA256 = "b21031b5b23f427f5f9d947410aafc0ce51df6cf59e0b4ee7d2b24bd7f74b269"
LICENSE_SHA256 = "d07c0367e2861e7fe70fa1b679f879f4fa2f9138ade4457d44ecf8b2e135bb45"
NOTICES_SHA256 = "5893489721a3b53d54a5176350f7cf24d870219e61b2c52f6de2a630e1ffa411"


def download(url, digest):
    with urllib.request.urlopen(url, timeout=120) as response:
        content = response.read()
    if hashlib.sha256(content).hexdigest() != digest:
        raise RuntimeError(f"checksum mismatch: {url}")
    return content


def main():
    if len(sys.argv) != 3 or sys.argv[1] != "arm64":
        raise SystemExit("usage: fetch.py arm64 OUTPUT_DIRECTORY; ARM64 only")
    destination = Path(sys.argv[2])
    destination.mkdir(parents=True, exist_ok=True)
    content = download(RELEASE + "service-binaries-linux-arm64.zip", BUNDLE_SHA256)
    with zipfile.ZipFile(io.BytesIO(content)) as bundle:
        for member in bundle.infolist():
            name = member.filename
            if name != Path(name).name or name in ("", ".", ".."):
                raise RuntimeError(f"unexpected archive path: {name}")
            target = destination / name
            target.write_bytes(bundle.read(member))
            target.chmod(0o644 if name.endswith(".json") else 0o755)
    license_text = download(
        "https://raw.githubusercontent.com/NVIDIA/Personal-AI-Router/v1.0.0/LICENSE",
        LICENSE_SHA256,
    )
    (destination / "LICENSE.nvidia").write_bytes(license_text)
    (destination / "THIRD_PARTY_NOTICES.md").write_bytes(
        download(RELEASE + "THIRD_PARTY_NOTICES.md", NOTICES_SHA256))


if __name__ == "__main__":
    main()
