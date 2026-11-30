"""Drive one attached services-map deployment and record its actual CLI hooks."""
import errno
import fcntl
import http.client
import json
import os
from pathlib import Path
import shlex
import shutil
import signal
import socket
import subprocess
import sys
import time
import uuid

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
from managed_port import probe
from owned_process import owned_process
from compose_pair import read_service

SENTINEL = "/tmp/e2e-hook-release"
STARTED = "/tmp/e2e-hook-started"
SERVICES = ("fast", "slow")


def require(ok, reason):
    if not ok:
        raise ValueError(reason)


def task_ids(app):
    lines = subprocess.check_output(
        ["ctr", "--address", "/run/containerd/containerd.sock", "-n", "default", "tasks", "list"],
        text=True, timeout=5).splitlines()
    require(lines and lines[0].split() == ["TASK", "PID", "STATUS"], "missing ctr task table")
    owned = {}
    for line in lines[1:]:
        name, pid, state = line.split()
        if name.startswith(app + "_"):
            role = name[len(app) + 1:]
            require(state == "RUNNING" and int(pid) > 0 and role not in owned, line)
            owned[role] = int(pid)
    require(owned.keys() == set(SERVICES) and len(set(owned.values())) == 2, f"wrong tasks: {owned}")
    return owned


def append(journal, record):
    with journal.open("a") as fp:
        fcntl.flock(fp, fcntl.LOCK_EX)
        fp.write(json.dumps(record) + "\n")
        fp.flush()


def events(journal):
    with journal.open() as fp:
        fcntl.flock(fp, fcntl.LOCK_SH)
        return [json.loads(line) for line in fp]


def hook(journal, label, app, service, port):
    # Compare the group hook's instant of entry with task birth times from
    # /proc. A task appearing during the later ctr list must not count.
    if label == "group":
        tick = time.clock_gettime_ns(time.CLOCK_BOOTTIME) * os.sysconf("SC_CLK_TCK") // 10**9
    entry = dict(label=label, app=app, service=service, pid=os.getpid(), at=time.monotonic_ns())
    append(journal, dict(entry, phase="entry"))
    # Record the first attempt. Retrying here could conceal an early hook.
    if label == "group":
        tasks = task_ids(app)
        born = {role: int(Path(f"/proc/{pid}/stat").read_text().rsplit(")", 1)[1].split()[19])
                for role, pid in tasks.items()}
        require(0 < born["slow"] <= born["fast"] <= tick, f"task start order at group entry: {born}, {tick}")
        detail = dict(tasks=tasks, startTicks=born, entryTicks=tick)
    else:
        conn = http.client.HTTPConnection("127.0.0.1", port, timeout=3)
        try:
            conn.request("GET", "/ready")
            reply = conn.getresponse()
            require(reply.status == 200, f"{label}: HTTP {reply.status}")
            detail = dict(http=json.load(reply))
        except Exception as error:
            append(journal, dict(entry, phase="error", error=str(error)))
            raise
        finally:
            conn.close()
    append(journal, dict(entry, phase="observed", **detail))
    if label == "fast":
        # This real foreground child must be canceled and reaped by the CLI.
        signal.pause()


def configure(project, ports, image, journal):
    def action(label):
        args = ["exec", "python3", "-I", str(Path(__file__).resolve()), "hook", str(journal), label,
                "${WENDY_APP_ID}", "${WENDY_SERVICE_NAME}", str(ports.get(label, 0))]
        return {"postStart": {"cli": shlex.join(args)}}

    manifest = {"appId": project.name, "platform": "linux", "version": "1.0.0", "hooks": action("group"), "services": {}}
    for name, port in ports.items():
        probe(port)
        context = project / name
        context.mkdir()
        shutil.copyfile(project / "main.py", context / "main.py")
        entry = """import os, sys, time
from pathlib import Path
"""
        if name == "slow":
            entry += f"""Path({STARTED!r}).write_text(str(time.monotonic_ns()))
while not Path({SENTINEL!r}).exists():
    time.sleep(0.03)
"""
        (context / "entry.py").write_text(entry + 'os.execv(sys.executable, [sys.executable, "-u", "main.py"])\n')
        (context / "Dockerfile").write_text(
            f'FROM {image}\nWORKDIR /app\nCOPY entry.py main.py ./\nCMD ["python3","-u","entry.py"]\n')
        manifest["services"][name] = dict(
            context=name, entitlements=[{"type": "network", "mode": "host"}],
            env={"E2E_HTTP_VERSION": name, "E2E_HTTP_PORT": str(port)},
            readiness={"tcpSocket": {"port": port}, "timeoutSeconds": 120}, hooks=action(name))
    manifest["services"]["fast"]["dependsOn"] = ["slow"]
    (project / "wendy.json").write_text(json.dumps(manifest))


def collect(rows, app, expected):
    entered, observed = {}, {}
    for row in rows:
        label = row["label"]
        require(label in expected and row["app"] == app and row["service"] == ("" if label == "group" else label),
                f"unexpected hook scope: {row}")
        if row["phase"] == "entry":
            require(label not in entered and type(row["pid"]) is int and row["pid"] > 0, f"duplicate/invalid entry: {row}")
            entered[label] = row
        else:
            require(row["phase"] == "observed" and label in entered and label not in observed
                    and all(row[k] == entered[label][k] for k in ("pid", "at")), f"invalid hook outcome: {row}")
            observed[label] = row
    return observed


def wait_hooks(proc, app, journal, labels, timeout):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        require(proc.poll() is None, f"attached run exited early: {proc.returncode}")
        seen = collect(events(journal), app, labels)
        if seen.keys() == labels:
            return seen
        time.sleep(0.05)
    raise TimeoutError(f"timed out waiting for {labels}, journal={events(journal)}")


def match_http(name, app, row, direct):
    reported = row["http"]
    require(reported["app"] == direct["app"] == app and reported["version"] == direct["version"] == name
            and uuid.UUID(reported["instance"]) == uuid.UUID(direct["instance"])
            and 0 < reported["requests"] < direct["requests"], f"{name}: {reported}, {direct}")


def release_program(app, started=STARTED, gate=SENTINEL):
    return f"""import json, os, time
from pathlib import Path
if os.environ['WENDY_APP_ID'] != {app!r} or os.environ['E2E_HTTP_VERSION'] != 'slow':
    raise RuntimeError('unexpected exec identity')
start = int(Path({started!r}).read_text())
stamp = time.monotonic_ns()
with open({gate!r}, 'x'):
    print(json.dumps(dict(app=os.environ['WENDY_APP_ID'], service='slow', started=start, released=stamp)))
"""


def release(app):
    sys.path.insert(0, str(HERE.parents[2] / "swift/WendyE2ETests/Support"))
    from mcp_stdio import session
    with session() as call:
        device = "127.0.0.1:50051"
        call("device_connect", {"device": device})
        status = call("wendy_status")
        require(status["command_target"]["device"] == device and status["auth"] == "logged_out", "wrong MCP target")
        result = call("container_exec", {"app_name": app + "_slow", "command": ["python3", "-c", release_program(app)],
                                         "timeout_seconds": 10})
        require(type(result["exit_code"]) is int and result["exit_code"] == 0
                and result["truncated"] is False and result["stderr"] == "", result)
        receipt = json.loads(result["stdout"])
        require(receipt["app"] == app and receipt["service"] == "slow"
                and 0 < receipt["released"] - receipt["started"] < 120_000_000_000, receipt)
        call("device_disconnect")
    return receipt


def check_release(ready, receipt):
    require(max(ready[k]["at"] for k in ("fast", "group")) < receipt["released"] <= ready["slow"]["at"],
            "hook entered on the wrong side of sentinel release")


def interrupt(proc, fast_pid):
    require(os.getpgid(fast_pid) == proc.pid and proc.poll() is None, "fast hook or attached CLI exited early")
    proc.send_signal(signal.SIGINT)
    require(proc.wait(timeout=30) == 0, f"attached run returned {proc.returncode}")
    # Test the CLI's shutdown before the driver's fallback can clean up a leak.
    try:
        os.killpg(proc.pid, 0)
    except ProcessLookupError:
        pass
    else:
        raise RuntimeError(f"attached CLI left a member of process group {proc.pid}")


def run(project, fast, slow, image, command):
    work = project / "hook-evidence"
    work.mkdir()
    journal = (work / "journal.jsonl").resolve()
    journal.touch(exist_ok=False)
    ports = dict(fast=fast, slow=slow)
    configure(project, ports, image, journal)
    try:
        with owned_process(command, work / "attached.log") as proc:
            early = wait_hooks(proc, project.name, journal, {"fast", "group"}, 240)
            pids = task_ids(project.name)
            require(early["group"]["tasks"] == pids, "group hook did not observe both original tasks")
            fast_http = read_service(project.name, fast)
            match_http("fast", project.name, early["fast"], fast_http)
            with socket.socket() as check:
                check.settimeout(2)
                require(check.connect_ex(("127.0.0.1", slow)) == errno.ECONNREFUSED, "slow port was ready early")
            print("Before slow release: " + json.dumps(dict(tasks=pids, fast=fast_http, slowPortClosed=slow)),
                  file=sys.stderr, flush=True)
            receipt = release(project.name)
            print("Container exec release: " + json.dumps(receipt), file=sys.stderr, flush=True)
            all_labels = {"fast", "group", "slow"}
            ready = wait_hooks(proc, project.name, journal, all_labels, 30)
            slow_http = read_service(project.name, slow)
            match_http("slow", project.name, ready["slow"], slow_http)
            require(task_ids(project.name) == pids and fast_http["instance"] != slow_http["instance"],
                    "service identities changed or were shared")
            check_release(ready, receipt)
            fast_pid = ready["fast"]["pid"]
            current_fast = read_service(project.name, fast)
            require(current_fast["instance"] == fast_http["instance"] and current_fast["version"] == "fast"
                    and current_fast["requests"] > fast_http["requests"], "fast service changed during release")
            interrupt(proc, fast_pid)
        final = collect(events(journal), project.name, all_labels)
        require(final == ready, "journal changed during shutdown")
        print(json.dumps(dict(tasks=pids, fast=current_fast, slow=slow_http, release=receipt, hooks=final,
                              processGroup=proc.pid, fastHookPID=fast_pid)))
    finally:
        print("Hook journal: " + journal.read_text(), file=sys.stderr, flush=True)


if __name__ == "__main__":
    if sys.argv[1] == "hook":
        hook(Path(sys.argv[2]), *sys.argv[3:6], int(sys.argv[6]))
    elif sys.argv[1] == "run":
        run(Path(sys.argv[2]), int(sys.argv[3]), int(sys.argv[4]), sys.argv[5], sys.argv[6:])
    else:
        raise ValueError("unknown invocation")
