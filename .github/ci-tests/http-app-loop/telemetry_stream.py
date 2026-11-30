"""Observe two real app-filtered CLI streams and correlate them with HTTP responses."""
from contextlib import ExitStack
from datetime import datetime
import hashlib
import http.client
import json
import math
import os
from pathlib import Path
import re
import signal
import subprocess
import sys
import time
import uuid

sys.path.insert(0, str(Path(__file__).resolve().parent))
from compose_pair import read_service
from inspect_top import require
from owned_process import owned_process
from runtime_dashboard import App, request, task_pids

CLI = ["wendy", "--device", "127.0.0.1:50051", "--json", "device"]
COUNTER = "app.digest.requests"
DURATION = "app.digest.duration"


def rows(path, final=False):
    data = path.read_bytes()
    lines = data.split(b"\n")
    require(not final or not lines[-1], "incomplete final JSON line")
    return [json.loads(line) for line in lines[:-1]]


def timestamp(text):
    require(datetime.fromisoformat(text.replace("Z", "+00:00")).utcoffset().total_seconds() == 0,
            f"invalid UTC timestamp {text}")


def verify_stream(entries, app, responses):
    """Validate every available row. Return true only after all four series are complete."""
    service = app.name + "_web"
    by_nonce = {r["nonce"]: r for r in responses}
    received = {"log": [], "span": [], COUNTER: [], DURATION: []}
    for row in entries:
        res = row["resource"]
        kind = row["type"]
        require(row["service"] == res["service.name"], "inconsistent service identity")
        if kind == "metric" and row["name"] in ("container.cpu.usage", "container.memory.usage"):
            require(row["service"] in (app.name, service) and res["service.namespace"] == "wendy",
                    "foreign Agent container metric")
            continue
        require(row["service"] == service and res["wendy.app.name"] == app.name
                and res["service.instance.id"] == app.instance and res["telemetry.sdk.version"] == "1.45.2",
                "foreign SDK resource")
        if kind in ("log", "span"):
            nonce = row["attributes"]["request.nonce"]
            response = by_nonce[nonce]
            received[kind].append(nonce)
            if kind == "log":
                require(row["body"] == "computed digest " + nonce and row["severity"] == "INFO"
                        and row["severityNumber"] == 9 and row["timestampNano"] > 0, "wrong request log")
                timestamp(row["timestamp"])
            else:
                require(row["name"] == "GET /digest" and row["kind"] == "SPAN_KIND_SERVER"
                        and row["status"]["code"] == "STATUS_CODE_OK" and not row.get("parentSpanId")
                        and (row["traceId"], row["spanId"]) == (response["traceId"], response["spanId"]),
                        "wrong SDK server span")
                elapsed = row["endTimeNano"] - row["startTimeNano"]
                require(elapsed >= response["elapsedNs"] and row["durationMs"] == elapsed / 1e6,
                        "span does not enclose measured work")
                timestamp(row["startTime"])
                timestamp(row["endTime"])
        elif kind == "metric":
            name = row["name"]
            require(name in (COUNTER, DURATION), f"unexpected app instrument {name}")
            timestamp(row["timestamp"])
            received[name].append(row["value"])
            n = len(received[name])
            require(n <= len(responses) and type(row["value"]) in (int, float)
                    and math.isfinite(row["value"]), "extra or nonfinite metric")
            if name == COUNTER:
                require(row["metricType"] == "sum" and row["unit"] == "{request}"
                        and row["value"] == n, "wrong cumulative request count")
            else:
                mean = sum(r["elapsedNs"] for r in responses[:n]) / (n * 1e6)
                require(row["metricType"] == "histogram" and row["unit"] == "ms"
                        and math.isclose(row["value"], mean, rel_tol=1e-12), "wrong cumulative duration")
        else:
            raise ValueError(f"unexpected signal {kind}")
    for kind in ("log", "span"):
        require(received[kind] == list(by_nonce)[:len(received[kind])], "stale or duplicate " + kind)
    return all(len(v) == len(responses) for v in received.values())


def verify_replay(records, app, responses):
    expected = [r["nonce"] for r in responses[-2:]]
    require(len(records) == len(expected) == 2, "wrong finite replay length")
    for row, nonce in zip(records, expected):
        require(row["service"] == app.name + "_web" and row["severity"] == "INFO"
                and row["body"] == "computed digest " + nonce and row["attributes"]["request.nonce"] == nonce,
                "wrong finite replay row")
        timestamp(row["timestamp"])


def wait_for(process, predicate, label):
    deadline = time.monotonic() + 10
    while time.monotonic() < deadline:
        require(process.poll() is None, f"observer exited before {label}: {process.returncode}")
        if predicate():
            return
        time.sleep(0.05)
    raise TimeoutError(label)


def task_identity(app):
    pid = task_pids()[app.name + "_web"]
    proc = Path("/proc") / str(pid)
    env = (proc / "environ").read_bytes().split(b"\0")
    expected = {"OTEL_EXPORTER_OTLP_ENDPOINT": "http://127.0.0.1:" + os.environ["WENDY_E2E_TELEMETRY_GRPC_PORT"],
                "OTEL_EXPORTER_OTLP_PROTOCOL": "grpc", "OTEL_SERVICE_NAME": app.name + "_web",
                "OTEL_RESOURCE_ATTRIBUTES": "wendy.app.name=" + app.name}
    for key, value in expected.items():
        require([v for v in env if v.startswith(key.encode()+b"=")] == [f"{key}={value}".encode()],
                f"incorrect injected {key}")
    return [pid, int((proc / "stat").read_text().rsplit(")", 1)[1].split()[19])]


def digest_request(app, previous):
    nonce = str(uuid.uuid4())
    conn = http.client.HTTPConnection("127.0.0.1", app.port, timeout=12)
    try:
        conn.request("GET", "/digest/" + nonce)
        result = conn.getresponse()
        require(result.status == 200, f"HTTP {result.status}")
        response = app.validate(json.loads(result.read()))
    finally:
        conn.close()
    require(response["instance"] == app.instance and response["nonce"] == nonce
            and response["digest"] == hashlib.sha256(nonce.encode()).hexdigest()
            and response["ordinal"] == len(previous) + 1 and type(response["elapsedNs"]) is int
            and response["elapsedNs"] > 0, "wrong measured HTTP response")
    for key, width in (("traceId", 32), ("spanId", 16)):
        value = response[key]
        require(re.fullmatch(f"[0-9a-f]{{{width}}}", value) and int(value, 16)
                and all(r[key] != value for r in previous), f"invalid or reused SDK {key}")
    return response


def exclude_peer(entries, app, responses):
    forbidden = {app.name, app.instance}
    for r in responses:
        forbidden.update(r[k] for k in ("nonce", "traceId", "spanId"))
    for entry in entries:
        wire = json.dumps(entry)
        require(not any(marker in wire for marker in forbidden), "peer identity in filtered stream")


def main(selected, peer, recording):
    apps = []
    initial_http = []
    for name, port in (selected, peer):
        data = read_service(name, int(port))
        app = App(name, port, data["instance"])
        initial_http.append(app.validate(data))
        apps.append(app)
    require(apps[0].name != apps[1].name and apps[0].instance != apps[1].instance
            and apps[0].port != apps[1].port, "shared app identity")
    before = [task_identity(a) for a in apps]
    history = [[], []]
    observers = []
    transcripts = [recording/(label+".jsonl") for label in ("selected", "peer")]
    env = dict(os.environ, WENDY_RUN_NO_CLOUD_FALLBACK="1")
    agent_log = Path(os.environ["WENDY_E2E_RUN_DIR"])/"managed-agent/stderr.log"
    with ExitStack() as stack:
        for i, app in enumerate(apps):
            offset = agent_log.stat().st_size
            err = stack.enter_context(transcripts[i].with_suffix(".stderr").open("xb"))
            proc = stack.enter_context(owned_process(CLI + ["telemetry-stream", "--app", app.name, "--logs",
                                       "--metrics", "--traces"], transcripts[i], env=env, stderr=err))
            observers.append(proc)
            print("Observing", app.name, "PID", proc.pid, "argv", proc.args, flush=True)
            def subscribed():
                with agent_log.open("rb") as f:
                    f.seek(offset)
                    registered = {json.loads(line).get("msg") for line in f.read().split(b"\n")[:-1]
                                  if line.startswith(b"{")}
                return all(f"Stream{s} client connected" in registered for s in ("Logs","Metrics","Traces"))
            wait_for(proc, subscribed, "three real Agent subscriptions")
        # A first response establishes the SDK baseline in each stream.
        for i in [0, 1, 0, 1, 0]:
            r = digest_request(apps[i], history[i])
            print("HTTP", json.dumps(r), flush=True)
            history[i].append(r)
            wait_for(observers[i], lambda: verify_stream(rows(transcripts[i]), apps[i], history[i]),
                     "correlated log, server span, request sum and duration")
        replay = subprocess.run(CLI + ["logs", "--app", apps[0].name, "--tail", "2", "--no-follow"],
                                env=env, capture_output=True, timeout=15)
        (recording/"replay.jsonl").write_bytes(replay.stdout)
        (recording/"replay.stderr").write_bytes(replay.stderr)
        require(replay.returncode == 0 and not replay.stderr, f"replay {replay.returncode}: {replay.stderr!r}")
        verify_replay(rows(recording/"replay.jsonl", final=True), apps[0], history[0])
        for i, proc in enumerate(observers):
            require(proc.poll() is None, "early observer exit")
            os.killpg(proc.pid, signal.SIGINT)
            code = proc.wait(timeout=6)
            print("Cancelled observer", proc.pid, "exit", code, flush=True)
            require(code == 0, f"observer cancellation exit {code}")
            require(not transcripts[i].with_suffix(".stderr").read_bytes(), "observer diagnostic")
    after = []
    final_http = []
    for i, proc in enumerate(observers):
        try:
            os.killpg(proc.pid, 0)
        except ProcessLookupError:
            pass
        else:
            raise ValueError("observer group survived cancellation")
        entries = rows(transcripts[i], final=True)
        require(verify_stream(entries, apps[i], history[i]), "partial final stream")
        exclude_peer(entries, apps[1-i], history[1-i])
        after.append(task_identity(apps[i]))
        final_http.append(request(apps[i]))
        require(after[i] == before[i] and final_http[i]["instance"] == apps[i].instance
                and final_http[i]["requests"] > initial_http[i]["requests"], "serving app changed")
    result = dict(apps=[a.name for a in apps], initialTasks=before, finalTasks=after,
                  initialHTTP=initial_http, finalHTTP=final_http, responses=history,
                  observers=[dict(pid=p.pid,exit=p.returncode) for p in observers])
    (recording/"telemetry-receipt.json").write_text(json.dumps(result, indent=2))
    print("Final telemetry receipt", json.dumps(result))


if __name__ == "__main__":
    selected, port, peer, other, directory = sys.argv[1:]
    main((selected, port), (peer, other), Path(directory))
