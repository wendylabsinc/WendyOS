"""Run the G1 reliability matrix across independent local simulator processes."""

import argparse
import json
import multiprocessing
import os
import queue
import signal
import threading
import time
from collections import Counter
from pathlib import Path
from urllib.parse import urlsplit
from urllib.request import Request, urlopen

import benchmark
from reliability_matrix import expand, outcome, summarize, trial_options


class Cancelled(RuntimeError):
    pass


def atomic_json(path, value):
    temporary = path.with_suffix(path.suffix + ".tmp")
    with temporary.open("w") as stream:
        json.dump(value, stream, indent=2, allow_nan=False)
        stream.write("\n")
        stream.flush()
        os.fsync(stream.fileno())
    temporary.replace(path)


def validate_urls(urls):
    ports = set()
    result = []
    for url in urls:
        p = urlsplit(url)
        if (
            p.scheme != "http"
            or p.hostname not in ("127.0.0.1", "localhost", "::1")
            or p.path not in ("", "/")
            or p.query
            or p.fragment
            or p.username
            or p.password
        ):
            raise ValueError("Every simulator URL must be a loopback HTTP endpoint")
        port = p.port or 80
        if port in ports:
            raise ValueError("Workers must use independent simulator ports")
        ports.add(port)
        result.append(url.rstrip("/"))
    if not result:
        raise ValueError("Provide at least one simulator URL")
    return result


def assignments(cases, workers):
    return [cases[index::workers] for index in range(workers)]


def read_state(url, path):
    with urlopen(
        Request(url + path, headers={"X-Twin-Task": "1"}), timeout=10
    ) as response:
        return json.load(response)


def preflight(url, expected=None):
    state = read_state(url, "/api/twin")
    if state.get("robot") != "g1":
        raise ValueError(f"{url} is not a G1 simulator")
    if state.get("busy") or state.get("recording"):
        raise ValueError(f"{url} has an active task or recording")
    if not state.get("capabilities", {}).get("reliability_environment"):
        raise ValueError(f"{url} lacks reliability matrix support")
    identity = {key: state["room"][key] for key in ("archive", "revision")}
    if expected is not None and identity != expected:
        raise ValueError(f"{url} has a different imported site")
    runtime = read_state(url, "/api/status")
    if runtime.get("simulation") is not True:
        raise ValueError(f"{url} did not identify itself as a simulation")
    if not runtime.get("healthy") or not runtime.get("ready"):
        raise ValueError(f"{url} is not healthy and ready; wait for simulator startup")
    return identity


def performance(state):
    keys = (
        "real_time_factor",
        "physics_p95_ms",
        "physics_age_ms",
        "overruns",
        "policy_p95_ms",
    )
    return {
        "captured_unix_s": time.time(),
        "healthy": state.get("healthy"),
        "ready": state.get("ready"),
        "metrics": {key: state.get("metrics", {}).get(key) for key in keys},
    }


class OwnedRequests:
    """Keep the existing trial implementation and scope its Stop to its episode."""

    def __init__(self, request, cancel):
        self.request, self.cancel = request, cancel
        self.lock = threading.RLock()
        self.active_id = None

    def stop(self):
        with self.lock:
            if self.active_id is None:
                return None
            state = self.request("/api/twin")
            if (
                state.get("busy")
                and (state.get("last") or {}).get("id") == self.active_id
            ):
                return self.request("/tasks/stop", {"episode_id": self.active_id})
            return None

    def __call__(self, path, data=None):
        if path == "/tasks/stop":
            return self.stop()
        if self.cancel.is_set():
            raise Cancelled("Batch cancelled")
        if path == "/tasks/run":
            with self.lock:
                if self.cancel.is_set():
                    raise Cancelled("Batch cancelled before starting the next episode")
                result = self.request(path, data)
                self.active_id = result["id"]
            if self.cancel.is_set():
                self.stop()
                raise Cancelled("Batch cancelled while the episode was starting")
            return result
        return self.request(path, data)

    def finished(self):
        with self.lock:
            self.active_id = None


def worker(index, url, cases, identity, directory, cancel, events):
    # Spawn gives each worker its own benchmark module and BASE value.
    benchmark.BASE = url
    original = benchmark.request
    owned = OwnedRequests(original, cancel)
    benchmark.request = owned
    done = threading.Event()

    def watch_cancel():
        while not done.wait(0.1):
            if cancel.is_set():
                try:
                    owned.stop()
                except (OSError, ValueError, RuntimeError) as exc:
                    events.put(
                        {"kind": "stop_error", "worker": index, "error": str(exc)}
                    )
                return

    watcher = threading.Thread(target=watch_cancel, daemon=True)
    watcher.start()
    case = None
    try:
        preflight(url, identity)
        with (Path(directory) / f"worker-{index:02d}.jsonl").open("x") as output:
            for case in cases:
                if cancel.is_set():
                    break
                state = owned("/api/twin")
                if any(state["room"][key] != identity[key] for key in identity):
                    raise RuntimeError("Imported site changed during the matrix")
                if state.get("busy") or state.get("recording"):
                    raise RuntimeError("Another task or recording took this simulator")
                events.put(
                    {"kind": "started", "worker": index, "case_id": case["case_id"]}
                )
                options = trial_options(case)
                before = performance(owned("/api/status"))
                result = benchmark.trial(
                    case["command"], identity["archive"], "expert", **options
                )
                telemetry_error = None
                try:
                    after = performance(original("/api/status"))
                except (OSError, ValueError, RuntimeError) as exc:
                    telemetry_error = str(exc)
                    after = {"error": telemetry_error}
                row = {
                    "schema": "wendy.reliability-result.v1",
                    "case": case,
                    "room_revision": identity["revision"],
                    "result": result,
                    "runtime": {"before": before, "after": after},
                }
                output.write(json.dumps(row, allow_nan=False) + "\n")
                output.flush()
                os.fsync(output.fileno())
                events.put(
                    {
                        "kind": "result",
                        "worker": index,
                        "case_id": case["case_id"],
                        "outcome": outcome(result),
                    }
                )
                if result.get("status") == "stopped":
                    cancel.set()
                    break
                if telemetry_error:
                    raise RuntimeError(
                        "Cannot verify simulator after trial: " + telemetry_error
                    )
                # The trial may observe terminal status just before the server
                # finishes its persistence/owner cleanup. Do not start over it.
                deadline = time.monotonic() + 10
                while True:
                    state = owned("/api/twin")
                    if (state.get("last") or {}).get("id") != result["id"]:
                        raise RuntimeError("The active episode changed during cleanup")
                    if not state.get("busy"):
                        break
                    if time.monotonic() >= deadline:
                        raise RuntimeError("Simulator did not finish episode cleanup")
                    cancel.wait(0.05)
                owned.finished()
    except Cancelled:
        pass
    except Exception as exc:  # noqa: BLE001 -- every worker fault must cancel peers and be recorded
        events.put(
            {
                "kind": "error",
                "worker": index,
                "case_id": case["case_id"] if case else None,
                "error": f"{type(exc).__name__}: {exc}",
            }
        )
        cancel.set()
    finally:
        if cancel.is_set():
            try:
                owned.stop()
            except (OSError, ValueError, RuntimeError) as exc:
                events.put({"kind": "stop_error", "worker": index, "error": str(exc)})
        done.set()
        watcher.join(timeout=0.2)
        benchmark.request = original
        events.put({"kind": "done", "worker": index})


def collect(directory, cases, errors=None):
    rows = []
    for path in sorted(directory.glob("worker-*.jsonl")):
        with path.open() as stream:
            for number, line in enumerate(stream, 1):
                if not line.strip():
                    continue
                try:
                    rows.append(json.loads(line))
                except ValueError:
                    if errors is None:
                        raise
                    errors.append(
                        {
                            "error": f"Invalid result row in {path.name}:{number}; other complete rows preserved"
                        }
                    )
    order = {case["case_id"]: index for index, case in enumerate(cases)}
    ids = [row["case"]["case_id"] for row in rows]
    if len(set(ids)) != len(ids) or set(ids) - set(order):
        raise ValueError("Worker results contain duplicate or unexpected cases")
    rows.sort(key=lambda row: order[row["case"]["case_id"]])
    with (directory / "combined-results.jsonl").open("x") as stream:
        for row in rows:
            stream.write(json.dumps(row, allow_nan=False) + "\n")
        stream.flush()
        os.fsync(stream.fileno())
    return rows


def run(matrix, directory, urls, deadline_seconds=30000):
    urls = validate_urls(urls)
    matrix_bytes = matrix.read_bytes()
    cases = [case for case in expand(json.loads(matrix_bytes)) if case["robot"] == "g1"]
    if not cases or any(case["command"] != "localize" for case in cases):
        raise ValueError("This coordinator requires G1 localization cases")
    directory.mkdir(parents=True, exist_ok=False)
    (directory / "matrix.json").write_bytes(matrix_bytes)
    (directory / "plan.jsonl").write_text(
        "".join(json.dumps(case) + "\n" for case in cases)
    )
    ctx = multiprocessing.get_context("spawn")
    cancel, events = ctx.Event(), ctx.Queue()
    started = time.monotonic()
    state = {
        "schema": "wendy.reliability-batch.v1",
        "state": "preflight",
        "started_unix_s": time.time(),
        "planned": len(cases),
        "completed": 0,
        "outcomes": {},
        "workers": [
            {
                "index": i,
                "url": url,
                "planned": len(cases[i :: len(urls)]),
                "state": "pending",
            }
            for i, url in enumerate(urls)
        ],
        "errors": [],
    }
    atomic_json(directory / "status.json", state)
    children, previous = [], {}

    def consume(event):
        w = state["workers"][event["worker"]]
        if event["kind"] == "result":
            state["completed"] += 1
            counts = state["outcomes"]
            counts[event["outcome"]] = counts.get(event["outcome"], 0) + 1
            w["completed"] = w.get("completed", 0) + 1
        elif event["kind"] in ("error", "stop_error"):
            state["errors"].append(event)
        w.update(state=event["kind"], case_id=event.get("case_id", w.get("case_id")))

    def interrupt(signum, frame):
        state["cancel_reason"] = signal.Signals(signum).name
        cancel.set()

    try:
        for sig in (signal.SIGINT, signal.SIGTERM):
            previous[sig] = signal.signal(sig, interrupt)
        identity = None
        for url in urls:
            if cancel.is_set():
                raise Cancelled("Cancelled during preflight")
            identity = preflight(url, identity)
        state["room"] = identity
        for index, work in enumerate(assignments(cases, len(urls))):
            child = ctx.Process(
                target=worker,
                args=(
                    index,
                    urls[index],
                    work,
                    identity,
                    str(directory),
                    cancel,
                    events,
                ),
            )
            child.start()
            children.append(child)
        state["state"] = "running"
        cancellation_started = None
        last_write = 0.0
        while any(child.is_alive() for child in children):
            now = time.monotonic()
            if now - started >= deadline_seconds:
                state["cancel_reason"] = "global_deadline"
                cancel.set()
            for index, child in enumerate(children):
                if child.exitcode not in (None, 0) and not cancel.is_set():
                    state["errors"].append(
                        {
                            "worker": index,
                            "error": f"Worker exited with code {child.exitcode}",
                        }
                    )
                    cancel.set()
            if cancel.is_set():
                state["state"] = "cancelling"
                if cancellation_started is None:
                    cancellation_started = now
                if now - cancellation_started > 30:
                    for index, child in enumerate(children):
                        if child.is_alive():
                            child.terminate()
                            state["errors"].append(
                                {
                                    "worker": index,
                                    "error": "Worker exceeded cancellation grace period; Stop confirmation unavailable",
                                }
                            )
                    break
            try:
                consume(events.get(timeout=0.2))
            except queue.Empty:
                pass
            if time.monotonic() - last_write >= 0.5:
                state["elapsed_wall_s"] = time.monotonic() - started
                atomic_json(directory / "status.json", state)
                last_write = time.monotonic()
    except Cancelled as exc:
        cancel.set()
        state["cancel_reason"] = state.get("cancel_reason", str(exc))
    except Exception as exc:  # noqa: BLE001 -- retain the failure report and cancel owned workers
        cancel.set()
        state["errors"].append({"error": f"{type(exc).__name__}: {exc}"})
    finally:
        # A parent exception still gives each child's cancellation watcher time
        # to stop its own active episode before terminating transport processes.
        cleanup_deadline = time.monotonic() + 30
        for index, child in enumerate(children):
            child.join(timeout=max(0, cleanup_deadline - time.monotonic()))
            if child.is_alive():
                child.kill()
                child.join(timeout=2)
            if child.exitcode != 0:
                state["errors"].append(
                    {
                        "worker": index,
                        "error": f"Worker final exit code {child.exitcode}",
                    }
                )
        while True:
            try:
                consume(events.get_nowait())
            except queue.Empty:
                break
        for sig, handler in previous.items():
            signal.signal(sig, handler)
        try:
            rows = collect(directory, cases, state["errors"])
        except (OSError, ValueError, KeyError) as exc:
            state["errors"].append(
                {"error": f"Cannot collect complete result rows: {exc}"}
            )
            rows = []
        counts = dict(Counter(outcome(row["result"]) for row in rows))
        complete = (
            len(rows) == len(cases) and not state["errors"] and not cancel.is_set()
        )
        state.update(
            state="complete" if complete else "aborted",
            completed=len(rows),
            outcomes=counts,
            elapsed_wall_s=time.monotonic() - started,
            finished_unix_s=time.time(),
        )
        atomic_json(directory / "status.json", state)
        result = {
            **state,
            "complete": complete,
            "all_passed": complete and counts.get("passed", 0) == len(cases),
            "summary": summarize(rows),
            "missing_case_ids": [
                case["case_id"]
                for case in cases
                if case["case_id"] not in {row["case"]["case_id"] for row in rows}
            ],
        }
        atomic_json(directory / "result.json", result)
        events.close()
    return (
        0
        if result["all_passed"]
        else 1
        if complete
        else 130
        if cancel.is_set() and not state["errors"]
        else 2
    )


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "matrix",
        type=Path,
        nargs="?",
        default=Path(__file__).with_name("reliability-matrix.json"),
    )
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument(
        "--urls", nargs="+", default=[f"http://127.0.0.1:{8894 + i}" for i in range(4)]
    )
    parser.add_argument("--deadline-seconds", type=int, default=30000)
    args = parser.parse_args()
    if not 1 <= args.deadline_seconds <= 30000:
        parser.error("The global deadline must be between 1 and 30000 seconds")
    return run(args.matrix, args.output, args.urls, args.deadline_seconds)


if __name__ == "__main__":
    raise SystemExit(main())
