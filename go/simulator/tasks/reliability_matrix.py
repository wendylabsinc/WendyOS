"""Expand, run and summarize reproducible simulator benchmark matrices."""
import argparse
from collections import Counter, defaultdict
import hashlib
import itertools
import json
import math
from pathlib import Path
import sys
from urllib.parse import urlsplit

import benchmark
from scenario_environment import validate as validate_environment
from transport_faults import validate as validate_transport

AXES = {
    "localize": {"backend", "noise", "strategy", "environment", "transport", "speed_scale", "record_observations", "placement", "pose"},
    "doorway": {"scenario", "motion_profile"},
    "camera-localize": {"placement", "fov_knowledge", "hfov_deg", "noise", "reference", "fov_min_deg", "fov_max_deg", "yaw_offset_deg", "pitch_offset_deg", "roll_deg", "estimator", "reference_coverage"},
}


def expand(spec):
    if set(spec) - {"version", "suites", "coverage", "coverage_source"} or spec.get("version") != 1:
        raise ValueError("Matrix requires version 1 and suites")
    validate_coverage(spec)
    rows = []
    names = set()
    for suite in spec["suites"]:
        if set(suite) - {"name", "command", "robot", "seeds", "axes"}:
            raise ValueError("Unknown suite field")
        name, command, robot = suite["name"], suite["command"], suite["robot"]
        if not isinstance(name, str) or not name or name in names:
            raise ValueError("Suite names must be nonempty and unique")
        names.add(name)
        if command not in AXES or robot not in ("g1", "go2"):
            raise ValueError("Unsupported command or robot")
        axes, seeds = suite["axes"], suite["seeds"]
        if not isinstance(axes, dict) or set(axes) - AXES[command]:
            raise ValueError("Unknown matrix axis")
        if not isinstance(seeds, list) or not seeds or any(type(s) is not int or not 0 <= s <= 2**31-1 for s in seeds) or len(set(seeds)) != len(seeds):
            raise ValueError("Seeds must be unique nonnegative 31-bit integers")
        if any(not isinstance(v, list) or not v for v in axes.values()):
            raise ValueError("Every axis needs a nonempty list")
        count = len(seeds) * math.prod(len(v) for v in axes.values())
        if count + len(rows) > 100000:
            raise ValueError("Matrix exceeds 100000 trials; split the suites")
        for values in itertools.product(*axes.values()):
            options = dict(zip(axes, values))
            if command == "localize":
                options = {"backend": "native", "strategy": "stationary", "noise": "baseline",
                           "environment": {}, "transport": {}, "speed_scale": 1., **options}
                if options["backend"] not in ("demo", "native") or options["noise"] not in ("baseline", "mild", "moderate") or options["strategy"] not in ("stationary", "adaptive-viewpoint", "viewpoints", "scan", "explore"):
                    raise ValueError("Unsupported localization option")
                if options["backend"] == "demo" and (robot == "go2" or options["strategy"] in ("scan", "explore")):
                    raise ValueError("Demo backend requires G1 stationary or viewpoints trials; split the suites")
                options["environment"] = validate_environment(options["environment"])
                options["transport"] = validate_transport(options["transport"])
                if "record_observations" in options and type(options["record_observations"]) is not bool:
                    raise ValueError("record_observations must be boolean")
                if "placement" in options and options["placement"] not in ("auto", "random", "manual"):
                    raise ValueError("placement must be auto, random or manual")
                if "pose" in options:
                    pose = options["pose"]
                    if not isinstance(pose, dict) or set(pose) != {"cell", "heading_deg"}:
                        raise ValueError("pose requires exactly cell and heading_deg")
                    cell, heading = pose["cell"], pose["heading_deg"]
                    if not isinstance(cell, list) or len(cell) != 2 or any(type(v) is not int for v in cell):
                        raise ValueError("pose.cell requires two integer grid coordinates")
                    if type(heading) not in (int, float) or not math.isfinite(heading) or abs(heading) > 180:
                        raise ValueError("pose.heading_deg must be finite and between -180 and 180")
                    if options.get("placement", "manual") != "manual":
                        raise ValueError("An explicit pose requires manual placement; it cannot be rerolled")
                    options["pose"] = {"cell": list(cell), "heading_deg": heading}
                    options["placement"] = "manual"
                elif options.get("placement") == "manual":
                    raise ValueError("manual placement requires an explicit pose")
                speed = options["speed_scale"]
                if type(speed) not in (int, float) or not math.isfinite(speed) or not .25 <= speed <= 1:
                    raise ValueError("speed_scale must be between 0.25 and 1")
                if options["strategy"] == "stationary" and (speed != 1 or any(options["transport"][k] for k in options["transport"] if k.startswith("command_"))):
                    raise ValueError("Motion speed/command faults require a moving strategy")
            elif command == "camera-localize":
                from camera_config import validate
                options = validate(options)
            else:
                if robot != "go2" or set(options) != AXES[command]:
                    raise ValueError("Doorway suites require Go2, scenario and motion_profile")
                if options["motion_profile"] not in ("handoff", "smooth"):
                    raise ValueError("Unknown doorway motion profile")
                from doorway_benchmark import SCENARIOS
                if options["scenario"] not in SCENARIOS:
                    raise ValueError("Unknown doorway scenario")
            for seed in seeds:
                case = dict(suite=name, command=command, robot=robot, seed=seed, options=options)
                case["case_id"] = hashlib.sha256(json.dumps(case, sort_keys=True).encode()).hexdigest()[:20]
                rows.append(case)
    if not rows or len({r["case_id"] for r in rows}) != len(rows):
        raise ValueError("Matrix must contain distinct trials")
    return rows


def trial_options(case):
    """Translate a frozen condition into one exact task request, without rerolls."""
    options = dict(case["options"])
    if case["command"] == "localize":
        options.update(seed=case["seed"], noise_seed=case["seed"])
        options.setdefault("placement", "random")
        pose = options.pop("pose", None)
        if pose is not None:
            options.update(placement="manual", cell=list(pose["cell"]), heading_deg=pose["heading_deg"])
    return options


def validate_coverage(spec):
    """Coverage requirements are not executable trials or passing results."""
    entries = spec.get("coverage", [])
    if not isinstance(entries, list):
        raise ValueError("coverage must be a list")
    suite_names = {s["name"] for s in spec["suites"]}
    ids = set()
    fields = {"id", "title", "robots", "status", "suites", "scenario", "expected", "metrics", "requires", "sources"}
    for entry in entries:
        if not isinstance(entry, dict) or set(entry) != fields:
            raise ValueError("Coverage entries require exactly the documented fields")
        for field in ("id", "title", "scenario", "expected", "requires"):
            if not isinstance(entry[field], str) or not entry[field].strip():
                raise ValueError(f"Coverage {field} must be nonempty text")
        if entry["id"] in ids:
            raise ValueError("Duplicate coverage ID")
        ids.add(entry["id"])
        for field in ("robots", "suites", "metrics", "sources"):
            values = entry[field]
            if not isinstance(values, list) or any(not isinstance(v, str) or not v for v in values) or len(set(values)) != len(values):
                raise ValueError(f"Invalid coverage {field}")
        if set(entry["robots"]) - {"g1", "go2"} or not entry["metrics"] or not entry["sources"]:
            raise ValueError("Coverage requires valid robots, metrics and sources")
        if set(entry["suites"]) - suite_names:
            raise ValueError("Coverage references unknown suite")
        if entry["status"] not in ("partial", "planned"):
            raise ValueError("Coverage status must be partial or planned; it is not a test result")
        if (entry["status"] == "partial") != bool(entry["suites"]):
            raise ValueError("Only partial coverage links executable suites")


def outcome(result):
    if result.get("status") == "stopped":
        return "stopped"
    if result.get("confident") and result.get("localization_passed") is False:
        return "confident_wrong"
    if result.get("success"):
        return "passed"
    if result.get("failure_kind") == "setup_failed":
        return "setup_failed"
    preparation = result.get("preparation")
    if preparation and not preparation.get("ready") and not result.get("estimator_revision"):
        return "setup_failed"
    return "failed"


def quantiles(values):
    numbers = sorted(v for v in values if type(v) in (int, float) and math.isfinite(v))
    if not numbers:
        return dict(n=0, median=None, p95=None, maximum=None)
    def percentile(p):
        index = (len(numbers)-1)*p
        low = int(index)
        return numbers[low] + (numbers[min(low+1, len(numbers)-1)]-numbers[low])*(index-low)
    return dict(n=len(numbers), median=percentile(.5), p95=percentile(.95), maximum=numbers[-1])


def summarize(rows):
    groups = defaultdict(list)
    for row in rows:
        case = row["case"]
        identity = {k: case[k] for k in ("suite", "command", "robot", "options")}
        identity["room_revision"] = row.get("room_revision")
        key = json.dumps(identity, sort_keys=True)
        groups[key].append(row)
    reports = []
    for key, group in groups.items():
        results = [r["result"] for r in group]
        counts = Counter(outcome(r) for r in results)
        revisions = sorted({r["estimator_revision"] for r in results if r.get("estimator_revision")})
        reports.append(dict(case=json.loads(key), trials=len(results), outcomes=dict(counts),
                            estimator_revisions=revisions, mixed_estimator_revisions=len(revisions)>1,
                            pass_rate=counts["passed"]/len(results),
                            arrivals=sum(bool(r.get("arrived")) for r in results),
                            collisions=sum(bool(r.get("collision")) for r in results),
                            refusals=dict(Counter(r["refusal"] for r in results if r.get("refusal"))),
                            failures=[dict(case_id=r["case"]["case_id"], seed=r["case"]["seed"],
                                           outcome=outcome(r["result"]), reason=r["result"].get("error", r["result"].get("refusal")))
                                      for r in group if outcome(r["result"]) != "passed"],
                            metrics={field: quantiles(r.get(field) for r in results) for field in
                                     ("position_error_m", "heading_error_deg", "orientation_error_deg", "fov_error_deg", "time_to_confidence_s", "total_wall_s")}))
    return dict(schema="wendy.reliability-summary.v1", groups=reports,
                note="Metrics include only available measurements; setup failures and stops remain in denominators.")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("matrix", type=Path, nargs="?")
    parser.add_argument("--run", action="store_true", help="Run on an already configured loopback simulator")
    parser.add_argument("--url", default=benchmark.BASE)
    parser.add_argument("--suite", help="Select a single named suite")
    parser.add_argument("--case-id", help="Replay one exact generated case")
    parser.add_argument("--coverage", action="store_true", help="List coverage requirements and missing adapters without running trials")
    parser.add_argument("--summarize", type=Path, help="Summarize a JSONL result file without contacting the simulator")
    parser.add_argument("--camera-room", type=Path, help="Imported room.json for offline fixed-camera trials")
    parser.add_argument("--camera-output", type=Path, help="New directory for camera images and results")
    parser.add_argument("--camera-reference", type=Path, help="Registered Gaussian RGB/depth reference manifest")
    parser.add_argument("--camera-workers", type=int, default=1, help="Offline camera estimator processes, 1–16")
    args = parser.parse_args()
    if args.coverage and (args.run or args.summarize or args.suite or args.case_id):
        parser.error("--coverage cannot be combined with execution, summaries or trial filters")
    if args.summarize:
        rows = [json.loads(line) for line in args.summarize.read_text().splitlines() if line.strip()]
        print(json.dumps(summarize(rows), indent=2))
        return 0
    if args.matrix is None:
        parser.error("Provide a matrix JSON file")
    try:
        spec = json.loads(args.matrix.read_text())
        cases = expand(spec)
    except (ValueError, KeyError, TypeError) as exc:
        parser.error(str(exc))
    coverage = spec.get("coverage", [])
    if args.coverage:
        print(json.dumps(dict(source=spec.get("coverage_source"), requirements=coverage), indent=2))
        return 0
    if coverage:
        print(f"{len(coverage)} coverage requirements are partial/planned, not executable results; inspect with --coverage", file=sys.stderr)
    cases = [c for c in cases if (not args.suite or c["suite"] == args.suite) and (not args.case_id or c["case_id"] == args.case_id)]
    if not cases:
        parser.error("No matching cases")
    if not args.run:
        for case in cases:
            print(json.dumps(case))
        print(f"{len(cases)} planned trials; use --run to execute", file=sys.stderr)
        return 0
    if any(c['command'] == 'camera-localize' for c in cases):
        if not all(c['command'] == 'camera-localize' for c in cases):
            parser.error('Select camera suites separately from live robot simulator suites')
        if args.camera_room is None or args.camera_output is None:
            parser.error('Camera runs need --camera-room and --camera-output')
        from fixed_camera_benchmark import run_cases
        return run_cases(cases, args.camera_room, args.camera_output, args.camera_reference, args.camera_workers)
    endpoint = urlsplit(args.url)
    if endpoint.scheme != "http" or endpoint.hostname not in ("127.0.0.1", "localhost", "::1") or endpoint.path not in ("", "/") or endpoint.query or endpoint.fragment or endpoint.username:
        parser.error("--url must be a loopback HTTP simulation URL")
    benchmark.BASE = args.url.rstrip("/")
    state = benchmark.request("/api/twin")
    if state.get("busy") or state.get("recording"):
        parser.error("Finish the active task and recording first")
    if any(c["robot"] != state.get("robot", "g1") for c in cases):
        parser.error("Select a suite matching the active simulator robot")
    if not state.get("capabilities", {}).get("reliability_environment"):
        parser.error("Simulator lacks reliability matrix support; rebuild its staged app first")
    archive, revision = state["room"]["archive"], state["room"]["revision"]
    passed = True
    for case in cases:
        state = benchmark.request("/api/twin")
        if (state["room"]["archive"], state["room"]["revision"]) != (archive, revision):
            raise RuntimeError("Imported site changed during matrix")
        options = trial_options(case)
        result = benchmark.trial(case["command"], archive, "expert", **options)
        print(json.dumps(dict(schema="wendy.reliability-result.v1", case=case, room_revision=revision, result=result)), flush=True)
        passed &= bool(result.get("success"))
        if result.get("status") == "stopped":
            return 130
    return 0 if passed else 1


if __name__ == "__main__":
    sys.exit(main())
