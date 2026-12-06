#!/usr/bin/env python3
"""Run named World simulation contracts and retain fresh, machine-readable results."""
import argparse
from collections import Counter, defaultdict
from datetime import datetime, timezone
import json
import os
from pathlib import Path
import re
import signal
import subprocess
import sys
import tempfile
import time

ROOT = Path(__file__).resolve().parents[3]
CATALOG = Path(__file__).with_name("capabilities.json")


def catalog(path=CATALOG):
    value = json.loads(path.read_text())
    if value.get("schema") != "wendy.world.capabilities.v1":
        raise ValueError("unknown capability catalog schema")
    rows = value["capabilities"]
    ids = set()
    for row in rows:
        if row["id"] in ids or not re.fullmatch(r"[a-z0-9.-]+", row["id"]):
            raise ValueError("invalid or duplicate capability id")
        ids.add(row["id"])
        if (row["tier"] not in ("fast", "spatial") or not row["devices"] or
                not row["evidence"] or not row["limits"] or
                not re.fullmatch(r"\./go/[a-zA-Z0-9_/-]+", row["package"]) or
                ".." in row["package"].split("/") or not row["tests"] or
                len(set(row["tests"])) != len(row["tests"]) or
                row.get("runner", "go") not in ("go", "python") or
                any(not re.fullmatch(r"test_[A-Za-z0-9_.]+" if row.get("runner") == "python" else
                                     r"Test[A-Za-z0-9_]+", name) for name in row["tests"])):
            raise ValueError(f"invalid capability: {row['id']}")
    if not rows:
        raise ValueError("empty capability catalog")
    return rows


def select(rows, ids=(), device=None, tier=None):
    unknown = set(ids) - {row["id"] for row in rows}
    if unknown:
        raise ValueError(f"unknown capabilities: {sorted(unknown)}")
    selected = [row for row in rows if (not ids or row["id"] in ids)
                and (device is None or device in row["devices"])
                and (tier == "all" or row["tier"] == (tier or "fast") or (ids and tier is None))]
    if not selected:
        raise ValueError("selection contains no capabilities")
    return selected


def stop(process):
    # Also reap descendants if the group leader already exited.
    try:
        os.killpg(process.pid, signal.SIGKILL)
    except ProcessLookupError:
        pass
    process.wait()


def execute(argv, log, env, timeout):
    started = time.monotonic()
    with log.open("wb") as output:
        process = subprocess.Popen(argv, cwd=ROOT, env=env, stdin=subprocess.DEVNULL,
                                   stdout=output, stderr=subprocess.STDOUT, start_new_session=True)
        try:
            code = process.wait(timeout=timeout)
        except subprocess.TimeoutExpired:
            stop(process)
            return {"exit_code": None, "error": "process deadline exceeded", "seconds": time.monotonic()-started}
        except BaseException:
            stop(process)
            raise
    return {"exit_code": code, "seconds": time.monotonic()-started}


def assess(row, events, code, repeat):
    package = "github.com/wendylabsinc/wendy/" + row["package"][2:]
    passed = Counter()
    problems = []
    for event in events:
        if event.get("Package") != package:
            continue
        name = event.get("Test", "")
        root = name.split("/", 1)[0]
        action = event.get("Action")
        if root in row["tests"]:
            if action in ("skip", "fail"):
                problems.append(f"{action}: {name}")
            if action == "pass" and name == root:
                passed[name] += 1
    for name in row["tests"]:
        if passed[name] != repeat:
            problems.append(f"{name}: expected {repeat} passes, observed {passed[name]}")
    if code != 0:
        problems.append(f"package process exit: {code}")
    if not any(e.get("Package") == package and e.get("Action") == "pass" and not e.get("Test") for e in events):
        problems.append("package did not complete successfully")
    return {"status": "failed" if problems else "passed", "problems": problems,
            "test_passes": dict(passed)}


def events_from(path):
    events = []
    for line in path.read_text(errors="replace").splitlines():
        try:
            value = json.loads(line)
            if isinstance(value, dict):
                events.append(value)
        except json.JSONDecodeError:
            pass  # Compiler diagnostics remain in the log; exit status is checked.
    return events


def git(*args):
    return subprocess.check_output(["git", *args], cwd=ROOT, text=True, timeout=10).strip()


def run(rows, chosen, output, repeat=1, seeds="1", race=False, timeout=300):
    env = dict(os.environ, SPATIAL_SEEDS=seeds)
    report = {"schema": "wendy.world.capability-results.v1", "origin": "simulated",
              "started_at": datetime.now(timezone.utc).isoformat(), "revision": git("rev-parse", "HEAD"),
              "worktree_changes": git("status", "--porcelain"), "repeat": repeat,
              "spatial_seeds": seeds, "race": race, "capabilities": [dict(r, status="not_run") for r in rows]}
    by_id = {row["id"]: row for row in report["capabilities"]}
    report_path = output / "report.json"
    def save():
        report_path.write_text(json.dumps(report, indent=2) + "\n")
    save()
    try:
        if any(row.get("build_sensorlink_sim") for row in chosen):
            binary = output / "sensorlink-sim"
            build = execute(["go", "build", "-o", str(binary), "./go/cmd/sensorlink-sim"],
                            output / "build.log", env, timeout)
            report["sensorlink_build"] = build
            if build["exit_code"] != 0:
                raise RuntimeError("SensorLink simulator build failed; see build.log")
            env["WENDY_SENSORLINK_UPSTREAM_SIM"] = str(binary)
        groups = defaultdict(list)
        for row in chosen:
            groups[(row.get("runner", "go"), row["package"])].append(row)
        for index, ((runner, package), members) in enumerate(groups.items()):
            names = sorted({name for row in members for name in row["tests"]})
            command = ["go", "test", "-json", f"-count={repeat}", f"-timeout={timeout}s",
                       "-run", "^(" + "|".join(names) + ")$", package]
            if race:
                command.insert(2, "-race")
            if runner == "python":
                command = [sys.executable, str(Path(__file__).with_name("python_contracts.py")),
                           "--package", package, "--repeat", str(repeat), *names]
            log = output / f"package-{index}.jsonl"
            print(f"Running {', '.join(row['id'] for row in members)}", flush=True)
            result = execute(command, log, env, timeout + 60)
            events = events_from(log)
            for row in members:
                status = assess(row, events, result["exit_code"], repeat)
                by_id[row["id"]].update(status, command=command, log=log.name, process=result)
                print(f"  {status['status']}: {row['id']}", flush=True)
            save()
    except (OSError, RuntimeError, KeyboardInterrupt) as exc:
        report["error"] = str(exc) or "interrupted"
    report["passed"] = not report.get("error") and all(by_id[r["id"]]["status"] == "passed" for r in chosen)
    save()
    return report


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--list", action="store_true", help="list contracts without running them")
    parser.add_argument("--capability", action="append", default=[], help="exact capability id; repeatable")
    parser.add_argument("--device", choices=("go2", "ip-camera", "esp32-sensorlink"))
    parser.add_argument("--tier", choices=("fast", "spatial", "all"))
    parser.add_argument("--repeat", type=int, default=1)
    parser.add_argument("--seeds", default="1", help="comma-separated uint64 spatial seeds")
    parser.add_argument("--race", action="store_true")
    parser.add_argument("--timeout", type=int, default=300, help="seconds per Go package")
    parser.add_argument("--out", type=Path, help="new result directory outside the repository")
    args = parser.parse_args()
    try:
        if not 1 <= args.repeat <= 100 or not 1 <= args.timeout <= 3600:
            raise ValueError("repeat must be 1..100 and timeout 1..3600")
        if not args.seeds or any(not s.isdecimal() or not 0 <= int(s) < 2**64 for s in args.seeds.split(",")):
            raise ValueError("seeds must be comma-separated uint64 values")
        rows = catalog()
        chosen = select(rows, args.capability, args.device, args.tier or ("all" if args.list else None))
        if args.list:
            print(json.dumps(chosen, indent=2))
            return 0
        if args.out:
            output = args.out.expanduser().resolve()
            if output.is_relative_to(ROOT):
                raise ValueError("results must be outside the repository")
            output.mkdir(parents=True, exist_ok=False)
        else:
            output = Path(tempfile.mkdtemp(prefix="wendy-world-capabilities-"))
    except (ValueError, OSError) as exc:
        parser.error(str(exc))
    print(f"Results: {output}", flush=True)
    result = run(rows, chosen, output, args.repeat, args.seeds, args.race, args.timeout)
    print(f"Report: {output / 'report.json'}", flush=True)
    return 0 if result["passed"] else 1


if __name__ == "__main__":
    raise SystemExit(main())
