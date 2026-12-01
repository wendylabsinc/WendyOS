"""Observe build-time RELEASE bytes in both running containers across a Compose redeploy."""
import hashlib
import json
from pathlib import Path
import re
import shlex
import shutil
import stat
import subprocess
import sys
import tempfile
import uuid

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
from compose_pair import read_service, task_ids
from owned_process import owned_process

SERVICES = ("greeter", "reporter")
DEFAULTS = {"greeter": "welcome", "reporter": "report"}
OVERRIDE = "rc 2,a=b"
CTR = ["ctr", "--address", "/run/containerd/containerd.sock", "-n", "default"]


def require(condition, message):
    if not condition:
        raise ValueError(message)


def prepare(project, ports, image):
    project.mkdir()
    services = {}
    for role in SERVICES:
        context = project / role
        context.mkdir()
        shutil.copyfile(HERE.parent / "compose-hello" / role / (role + ".py"), context / (role + ".py"))
        shutil.copyfile(HERE / "main.py", context / "main.py")
        # Keep the existing greeter/reporter payloads. The HTTP process then
        # serves the value read from the file written at image build time.
        entry = (f'python3 -u {role}.py && export E2E_HTTP_VERSION="{role}:$(cat /app/release)" '
                 '&& exec python3 -u main.py')
        (context / "Dockerfile.release").write_text(
            f"FROM {image}\nWORKDIR /app\nCOPY {role}.py main.py ./\nARG RELEASE\n"
            'RUN printf %s "$RELEASE" > /app/release\n'
            + "CMD " + json.dumps(["sh", "-ec", entry]) + "\n")
        services[role] = {
            "build": {"context": "./" + role, "dockerfile": "Dockerfile.release",
                      "args": {"RELEASE": DEFAULTS[role]}},
            "network_mode": "host", "environment": {"E2E_HTTP_PORT": str(ports[role])},
        }
    (project / "compose.yml").write_text(json.dumps({"services": services}))
    (project / "wendy.json").write_text(json.dumps({"appId": project.name, "version": "1.0.0"}))


def input_hashes(project):
    inputs = {}
    for path in sorted(project.rglob("*")):
        mode = path.lstat().st_mode
        record = {"mode": oct(mode)}
        if stat.S_ISREG(mode):
            record["sha256"] = hashlib.sha256(path.read_bytes()).hexdigest()
        else:
            require(stat.S_ISDIR(mode), f"unexpected project input {path}")
        inputs[str(path.relative_to(project))] = record
    return inputs


def output(*args):
    return subprocess.check_output(args, text=True, timeout=10)


def start_ticks(pid):
    return int(Path(f"/proc/{pid}/stat").read_text().rsplit(")", 1)[1].split()[19])


def task_service(app, role, port, pid):
    born = start_ticks(pid)
    http = read_service(app, port)
    listeners = output("ss", "-Hltnp", f"sport = :{port}").splitlines()
    require(len(listeners) == 1 and f"pid={pid}," in listeners[0], f"wrong listener for {app}_{role}: {listeners}")
    require(uuid.UUID(http["instance"]).int != 0 and http["requests"] > 0, f"invalid HTTP instance: {http}")
    return {"pid": pid, "startTicks": born, "instance": http["instance"], "version": http["version"]}


def observe(project, ports):
    app = project.name
    tasks = task_ids(app, SERVICES)
    image_rows = [row.split() for row in output(*CTR, "images", "ls").splitlines()[1:]]
    observed = {}
    for role, port in ports.items():
        container = app + "_" + role
        ref = f"localhost:5000/{app}-{role}:latest"
        info = json.loads(output(*CTR, "containers", "info", container))
        require(info["ID"] == container and info["Labels"]["sh.wendy/app.id"] == app
                and info["Labels"]["sh.wendy/service"] == role and info["Image"] == ref,
                f"container {container} does not use its own image {ref}")
        targets = [row[2] for row in image_rows if row[0] == ref]
        require(len(targets) == 1 and re.fullmatch("sha256:[0-9a-f]{64}", targets[0]), f"{ref}: {targets}")
        pid = tasks[role]
        record = task_service(app, role, port, pid)
        record["image"] = targets[0]
        root = Path(f"/proc/{pid}/root/app")
        payload = role + ".py"
        require((root / payload).read_bytes() == (project / role / payload).read_bytes(),
                f"{role}: running task has the wrong application payload")
        record["releaseHex"] = (root / "release").read_bytes().hex()
        observed[role] = record
    require(task_ids(app, SERVICES) == tasks and
            all(start_ticks(r["pid"]) == r["startTicks"] for r in observed.values()),
            "task changed during observation")
    return observed


def sentinel(app, port):
    pid = task_ids(app, ("web",))["web"]
    record = task_service(app, "web", port, pid)
    require(record["version"] == "1.0.0" and task_ids(app, ("web",))["web"] == pid
            and start_ticks(pid) == record["startTicks"],
            f"wrong sentinel version or process: {record}")
    return record


def verify_phase(observed, expected):
    require(observed.keys() == expected.keys() == set(SERVICES), "wrong Compose service membership")
    for role, value in expected.items():
        record = observed[role]
        require(record["version"] == f"{role}:{value}" and record["releaseHex"] == value.encode().hex(),
                f"{role}: baked bytes or served value differ from {value!r}: {record}")
    for field in ("pid", "instance", "image"):
        require(len({record[field] for record in observed.values()}) == 2, f"services share {field}")


def verify_redeployment(first, second):
    for role in SERVICES:
        old, new = first[role], second[role]
        require(new["image"] != old["image"], f"{role}: unchanged image target")
        require((new["pid"], new["startTicks"]) != (old["pid"], old["startTicks"])
                and new["instance"] != old["instance"], f"{role}: unchanged task or application process")


def run(app, ports, peer, peer_port, image, command):
    with tempfile.TemporaryDirectory(prefix="compose-build-arguments-") as tmp:
        project = Path(tmp) / app
        prepare(project, ports, image)
        inputs = input_hashes(project)
        healthy = sentinel(peer, peer_port)
        base = [*command, "--prefix", str(project)]
        print(json.dumps(dict(phase="baseline", inputs=inputs, peer=healthy)), file=sys.stderr, flush=True)
        first = None
        for phase, extra, expected in [
            ("defaults", [], DEFAULTS),
            ("overridden", ["--build-arg", "RELEASE=discard", "--build-arg", "RELEASE=" + OVERRIDE],
             dict.fromkeys(SERVICES, OVERRIDE)),
        ]:
            argv = base + extra
            print(shlex.join(argv), file=sys.stderr, flush=True)
            with owned_process(argv, Path(tmp) / (phase + ".log")) as proc:
                require(proc.wait(timeout=180) == 0, f"{phase}: wendy run failed ({proc.returncode})")
            actual = observe(project, ports)
            current_inputs = input_hashes(project)
            current_peer = sentinel(peer, peer_port)
            print(json.dumps(dict(phase=phase, inputs=current_inputs, services=actual, peer=current_peer)),
                  file=sys.stderr, flush=True)
            require(current_inputs == inputs, f"{phase}: project inputs changed")
            require(current_peer == healthy, f"{phase}: unrelated HTTP task changed")
            verify_phase(actual, expected)
            if first is None:
                first = actual
            else:
                verify_redeployment(first, actual)


if __name__ == "__main__":
    app, greeter, reporter, peer, peer_port, image, *command = sys.argv[1:]
    run(app, dict(zip(SERVICES, (int(greeter), int(reporter)))), peer, int(peer_port), image, command)
