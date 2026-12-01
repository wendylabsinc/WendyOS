"""Check the owned Ubuntu endpoint and decode its real GetAgentVersion response."""
import hashlib
import json
import os
from pathlib import Path
import re
import signal
import subprocess
import sys
import tempfile
import time

HOST = "wendy-e2e-lifecycle"
HTTP_FIXTURE = Path(__file__).resolve().parents[4]/".github/ci-tests/http-app-loop"

def rpc_identity(frame):
    from google.protobuf import descriptor_pb2, descriptor_pool, message_factory
    # GetAgentVersionResponse fields in go/proto/gen/agentpb/wendy_agent_v1_service.pb.go.
    schema = descriptor_pb2.FileDescriptorProto(name="identity.proto", syntax="proto3")
    msg = schema.message_type.add(name="Identity")
    fields = {"version":1, "os":3, "cpuArchitecture":4, "binarySha256":20, "hostname":21}
    for name, number in fields.items():
        msg.field.add(name=name, number=number, label=1, type=descriptor_pb2.FieldDescriptorProto.TYPE_STRING)
    pool = descriptor_pool.DescriptorPool()
    pool.Add(schema)
    descriptor = pool.FindMessageTypeByName("Identity")
    require(len(frame)>5 and frame[0]==0 and int.from_bytes(frame[1:5],"big")==len(frame)-5,
            "incomplete GetAgentVersion response")
    response = message_factory.GetMessageClass(descriptor).FromString(frame[5:])
    return {name:getattr(response,name) for name in fields}


def require(ok, message):
    if not ok:
        raise RuntimeError(message)


def listeners(port):
    return subprocess.check_output(["ss", "-Hltnp", f"sport = :{port}"], text=True, timeout=3).splitlines()


def isolation(update=False):
    require(sys.platform == "linux" and os.uname().nodename == HOST,
            "requires the private lifecycle guest")
    if not update:
        require(os.geteuid() != 0, "campaign lifecycle requires an unprivileged Agent")
    require(os.listdir("/sys/class/net") == ["lo"], "network namespace must contain only loopback")
    for kind in ("pid", "mnt", "net", "uts"):
        actual = os.readlink("/proc/self/ns/"+kind)
        outer = os.environ["WENDY_E2E_OUTER_"+kind.upper()]
        pattern = kind+r":\[[1-9][0-9]*\]"
        require(re.fullmatch(pattern, actual) and re.fullmatch(pattern, outer) and actual != outer,
                "missing private "+kind+" namespace")
    require(not listeners(50051) and not listeners(50052), "endpoint was already occupied")


def identity(pid, binary, state, native, expected=None):
    proc = Path("/proc")/str(pid)
    require((proc/"exe").samefile(binary), "serving the wrong executable")
    environment = (proc/"environ").read_bytes().split(b"\0")
    for key, value in (("GOCOVERDIR", native), ("WENDY_CONFIG_PATH",state), ("WENDY_DATA_DIR",state/"episodes")):
        require(os.fsencode(f"{key}={value}") in environment, "wrong Agent "+key)
    with (proc/"exe").open("rb") as f:
        digest = hashlib.file_digest(f,"sha256").hexdigest()
    if expected is not None:
        with expected.open("rb") as f:
            require(hashlib.file_digest(f, "sha256").hexdigest() == digest,
                    "running executable differs from the prepared production artifact")
    deadline = time.monotonic()+35
    while True:
        primary, secondary = listeners(50051), listeners(50052)
        require(all(f"pid={pid}," in row for row in primary+secondary), "foreign listener")
        if primary:
            break
        require(proc.exists() and time.monotonic()<deadline, "Agent readiness timed out")
        time.sleep(.1)
    # An empty protobuf request is one uncompressed five-byte gRPC frame.
    with tempfile.TemporaryDirectory() as scratch:
        headers = Path(scratch)/"headers"
        response = subprocess.check_output([
            "curl","--silent","--show-error","--fail","--noproxy","*","--max-time","8",
            "--http2-prior-knowledge","-H","content-type: application/grpc","-H","te: trailers",
            "-D",str(headers),"--data-binary","@-",
            "http://127.0.0.1:50051/wendy.agent.services.v1.WendyAgentService/GetAgentVersion"
        ],input=bytes(5),timeout=10)
        require(re.findall(r"^grpc-status:\s*(\d+)\s*$",headers.read_text(),re.I|re.M)==["0"],
                "GetAgentVersion did not complete with gRPC OK")
    wanted = dict(version="dev",os="ubuntu",cpuArchitecture="arm64",hostname=HOST,binarySha256=digest)
    require(rpc_identity(response)==wanted, "wrong GetAgentVersion identity")
    return json.dumps(dict(pid=pid, **wanted))


def signal_child(pid, ticks, sig, binary):
    # pidfd pins the kernel process even if the PID is recycled between inspection and delivery.
    fd = os.pidfd_open(pid)
    try:
        proc = Path("/proc")/str(pid)
        fields = (proc/"stat").read_text().rsplit(")",1)[1].split()
        require(int(fields[19]) == ticks and (proc/"exe").samefile(binary), "child identity changed")
        signal.pidfd_send_signal(fd, sig)
    finally:
        os.close(fd)


if __name__ == "__main__":
    if sys.argv[1:] == ["isolation"]:
        isolation()
    elif sys.argv[1:] == ["update-isolation"]:
        isolation(update=True)
        verifier = HTTP_FIXTURE/"verify_managed_agent.py"
        subprocess.run([sys.executable, "-I", str(verifier), "--preflight"], check=True, timeout=5)
    elif sys.argv[1] == "serving-task":
        sys.path.insert(0, str(HTTP_FIXTURE))
        from compose_build_args import sentinel
        print(json.dumps(sentinel(sys.argv[2], int(sys.argv[3])), sort_keys=True))
    elif sys.argv[1:] == ["closed"]:
        require(not listeners(50051) and not listeners(50052), "endpoint still listening")
    elif sys.argv[1] in ("term", "kill"):
        signal_child(int(sys.argv[2]),int(sys.argv[3]),{"term":signal.SIGTERM,"kill":signal.SIGKILL}[sys.argv[1]],Path(sys.argv[4]))
    else:
        print(identity(int(sys.argv[1]),*map(Path,sys.argv[2:])))
