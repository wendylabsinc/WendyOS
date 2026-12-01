"""Observe one private containerd task while Wendy starts the finite fixture."""
import json
from pathlib import Path
import select
import subprocess
import sys
import time

PAYLOAD = """import os, sys
app = os.environ["WENDY_APP_ID"]
print("stdout " + app)
print("stderr " + app, file=sys.stderr)
raise SystemExit(23)
"""


def stopped_app(cli, app):
    listing = subprocess.check_output([*cli, "device", "apps", "list"], timeout=10)
    [row] = [row for row in json.loads(listing) if row["name"] == app]
    services = [(service["name"], service["runningState"]) for service in row["services"]]
    if row["runningState"] != "STOPPED" or services != [("web", "STOPPED")]:
        raise ValueError(f"expected one stopped web service, got {row}")
    return row


def read_event(stream, topic, container):
    deadline = time.monotonic() + 5
    line = bytearray()
    while not line.endswith(b"\n"):
        remaining = deadline - time.monotonic()
        if remaining <= 0 or not select.select([stream], [], [], remaining)[0]:
            raise TimeoutError(f"no complete {topic} event for {container}")
        chunk = stream.read1(8192)
        if not chunk:
            raise RuntimeError(f"ctr events ended before {topic} for {container}")
        line.extend(chunk)
    # ctr prints a timestamp (with spaces), namespace, topic, and JSON payload.
    header, separator, payload = line.decode().partition(" {")
    if not separator or header.split()[-2:] != ["default", topic]:
        raise ValueError(f"unexpected containerd event: {line!r}")
    event = json.loads("{" + payload)
    if event["id"] != container:
        raise ValueError(f"expected {container}, got {event}")
    print(f"default {topic} {container} pid={event.get('pid')} exit={event.get('exit_status')}", file=sys.stderr)
    return event


def observe(app, cli):
    # The finite process exposes no endpoint. Compose supplies the service and its pinned image.
    Path(app, "wendy.json").write_text(json.dumps({"appId": app, "version": "1.0.0", "language": "python"}))
    compose_path = Path(app, "compose.yml")
    compose = json.loads(compose_path.read_text())
    compose["services"]["web"]["command"] = ["python3", "-u", "-c", PAYLOAD]
    compose_path.write_text(json.dumps(compose))

    container = app + "_web"
    ctr = ["ctr", "--address", "/run/containerd/containerd.sock", "-n", "default"]
    # Observing the actual create before invoking start proves the subscription is ready.
    filters = [f'namespace==default,topic=="{topic}",event.id=={container}'
               for topic in ("/containers/create", "/tasks/exit")]
    with subprocess.Popen([*ctr, "events", *filters], stdout=subprocess.PIPE) as observer:
        try:
            subprocess.run([*cli, "run", "--prefix", app, "--skip-cloud-registration", "--deploy",
                            "--no-restart"], check=True, stdout=sys.stderr, timeout=60)
            read_event(observer.stdout, "/containers/create", container)
            before = stopped_app(cli, app)
            if "exitCode" in before or "terminationReason" in before:
                raise ValueError(f"new app already has a termination record: {before}")

            start = subprocess.run([*cli, "device", "apps", "start", app], stdin=subprocess.DEVNULL,
                                   capture_output=True, text=True, timeout=30)
            print(f"attached start: exit={start.returncode} stdout={start.stdout!r} stderr={start.stderr!r}",
                  file=sys.stderr, flush=True)
            if start.returncode:
                raise RuntimeError(f"attached start failed: {start}")
            event = read_event(observer.stdout, "/tasks/exit", container)
            if event["container_id"] != container or type(event["pid"]) is not int or event["pid"] <= 1:
                raise ValueError(f"expected the init task of {container}, got {event}")
            if observer.poll() is not None:
                raise RuntimeError(f"ctr events exited early: {observer.returncode}")
        finally:
            observer.kill()

    return {"cliExit": start.returncode, "stdout": start.stdout, "stderr": start.stderr,
            "taskExit": event["exit_status"], "pid": event["pid"], "inventory": stopped_app(cli, app)}


if __name__ == "__main__":
    print(json.dumps(observe(sys.argv[1], sys.argv[2:])))
