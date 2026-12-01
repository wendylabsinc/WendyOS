"""Own the pinned SDK image inside the verified managed containerd namespace."""
import hashlib
import json
import os
from pathlib import Path
import subprocess
import sys
import uuid

sys.path.insert(0, str(Path(__file__).resolve().parent))
from inspect_top import ctr, require
from verify_managed_agent import verify_agent_identity, verify_runtime

IMAGE = "localhost/e2e-telemetry-sdk:1.45.2"
ARCHIVE = "4e6c15ae013aff152ea9972f6b44ea1605a6b0364c33ef250cb0d2bb7be1daec"



def prepare(receipt, run, binary):
    _, pid, owned = verify_agent_identity(run, binary)
    port = int(os.environ["WENDY_E2E_TELEMETRY_GRPC_PORT"])
    require(1024 <= port <= 65535 and port != 50051, "invalid managed OTLP port")
    inodes = {}
    for family, loopback in (("tcp", "0100007F"), ("tcp6", "00000000000000000000000001000000")):
        for line in (Path("/proc/net") / family).read_text().splitlines()[1:]:
            fields = line.split()
            address, number = fields[1].split(":")
            if int(number, 16) != port or fields[3] != "0A":
                continue
            require(address == loopback and f"socket:[{fields[9]}]" in owned, "foreign receiver listener")
            inodes[family] = fields[9]
    require("tcp" in inodes, "missing IPv4 loopback OTLP listener")
    require(f"WENDY_OTEL_PORT={port}".encode() in (Path(f"/proc/{pid}/environ")).read_bytes().split(b"\0"),
            "listener differs from the Agent gRPC receiver configuration")
    path = Path(os.environ["WENDY_E2E_TELEMETRY_SDK_ARCHIVE"])
    require(path.is_absolute() and path.resolve(strict=True) == path, "invalid SDK image path")
    baseline = {kind: sorted(ctr(kind, "ls", "-q")) for kind in ("tasks", "containers", "images")}
    require(IMAGE not in baseline["images"], "SDK image tag already exists")
    with path.open("rb") as stream:
        require(hashlib.file_digest(stream, "sha256").hexdigest() == ARCHIVE, "wrong SDK archive")
        stream.seek(0)
        with receipt.open("x") as f:
            json.dump(baseline, f)
        subprocess.run(["ctr", "-n", "default", "images", "import", "--local", "--no-unpack", "-"],
                       stdin=stream, check=True, timeout=60)
    require(set(ctr("images", "ls", "-q")) == set(baseline["images"]) | {IMAGE}, "unexpected imported refs")
    start = (Path(f"/proc/{pid}/stat").read_text().rsplit(")", 1)[1].split())[19]
    print(f"Verified managed OTLP 127.0.0.1:{port} PID {pid} start {start} socket inodes {inodes}")


def clean(receipt):
    if receipt.exists():
        verify_runtime()
        baseline = json.loads(receipt.read_text())
        if IMAGE in ctr("images", "ls", "-q"):
            ctr("images", "rm", IMAGE)
        for kind, expected in baseline.items():
            require(sorted(ctr(kind, "ls", "-q")) == expected, f"changed {kind} inventory")
        receipt.unlink()


if __name__ == "__main__":
    token = str(uuid.UUID(sys.argv[1]))
    receipt = Path.home() / ("sdk-image-" + token + ".json")
    if sys.argv[2:] == ["clean"]:
        clean(receipt)
    else:
        mode, run, binary = sys.argv[2:]
        require(mode == "prepare", "unexpected operation")
        prepare(receipt, Path(run), Path(binary))
