"""Repeat a task from reset in the local robot twin, writing one JSON result per trial."""

import argparse
import json
import sys
import time
from urllib.error import HTTPError
from urllib.request import Request, urlopen

BASE = "http://127.0.0.1:8894"


def request(path, data=None):
    req = Request(
        BASE + path,
        data=None if data is None else json.dumps(data).encode(),
        headers={"X-Twin-Task": "1", "Content-Type": "application/json"},
    )
    try:
        with urlopen(req, timeout=10) as response:
            return json.load(response)
    except HTTPError as exc:
        raise RuntimeError(json.load(exc).get("error", str(exc))) from exc


def trial(command, archive, controller, **options):
    if command != "localize":
        request("/tasks/reset", {"archive": archive})
    started = request(
        "/tasks/run",
        {"command": command, "archive": archive, "controller": controller, **options},
    )
    deadline = time.monotonic() + 420
    try:
        while True:
            if time.monotonic() >= deadline:
                raise TimeoutError("Simulator episode exceeded the benchmark wall deadline")
            state = request("/api/twin")
            result = state["last"]
            if result is None or result["id"] != started["id"]:
                raise RuntimeError("The active episode changed during the benchmark")
            if result["status"] != "running":
                return result
            time.sleep(0.25)
    except (KeyboardInterrupt, Exception):
        # A transport failure leaves command state uncertain. Stop and abort the batch.
        request("/tasks/stop", {"archive": archive})
        raise


def main():
    global BASE
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "command", help="e.g. 'walk to practice area' or 'pick up Coke can 1'"
    )
    parser.add_argument("--repeat", type=int, default=1)
    parser.add_argument("--url", default=BASE, help="Local simulation workbench URL")
    parser.add_argument("--robot", choices=["g1", "go2"], default="g1")
    parser.add_argument("--scenario", default="open-080", help="Doorway fixture name or all")
    parser.add_argument("--planner-only", action="store_true", help="Run doorway planner fixtures without a simulator")
    parser.add_argument("--controller", choices=["expert", "ros"], default="expert")
    parser.add_argument(
        "--seed",
        type=int,
        default=0,
        help="First localization seed. Each repetition advances it by one.",
    )
    parser.add_argument(
        "--strategy",
        choices=["stationary", "adaptive-viewpoint", "viewpoints", "explore", "scan"],
        default="stationary",
    )
    parser.add_argument("--placement", choices=["auto", "random"], default="auto")
    parser.add_argument("--backend", choices=["demo", "native"], default="demo")
    parser.add_argument(
        "--noise", choices=["baseline", "mild", "moderate"], default="baseline"
    )
    parser.add_argument(
        "--noise-seed", type=int, help="Noise seed, defaults to each placement seed"
    )
    args = parser.parse_args()
    from urllib.parse import urlsplit
    endpoint = urlsplit(args.url)
    if endpoint.scheme != "http" or endpoint.hostname not in ("localhost", "127.0.0.1", "::1") or endpoint.path not in ("", "/") or endpoint.query or endpoint.fragment or endpoint.username:
        parser.error("--url must be a loopback HTTP simulation URL")
    BASE = args.url.rstrip("/")
    if args.repeat < 1:
        parser.error("--repeat must be positive")
    if args.command == "doorway":
        from doorway_benchmark import SCENARIOS, scenario, planner_trial
        if args.robot != "go2":
            parser.error("Doorway benchmarks require --robot go2")
        names = list(SCENARIOS) if args.scenario == "all" else [args.scenario]
        if any(n not in SCENARIOS for n in names):
            parser.error("Unknown doorway scenario")
    elif args.planner_only:
        parser.error("--planner-only requires doorway")
    else:
        names = [None]
    if args.planner_only:
        results = [planner_trial(scenario(n)) for _ in range(args.repeat) for n in names]
        for result in results:
            print(json.dumps(result), flush=True)
        return 0 if all(r["success"] for r in results) else 1
    state = request("/api/twin")
    if state.get("robot", "g1") != args.robot:
        parser.error("The active simulator robot differs from --robot")
    room = state["room"]
    successes = 0
    samples = []
    for i in range(args.repeat * len(names)):
        options = (
            {
                "seed": args.seed + i,
                "placement": args.placement,
                "strategy": args.strategy,
                "backend": args.backend,
                "noise": args.noise,
                "noise_seed": args.noise_seed
                if args.noise_seed is not None
                else args.seed + i,
            }
            if args.command == "localize"
            else {}
        )
        if args.command == "doorway":
            options = {"scenario": names[i % len(names)]}
        result = trial(args.command, room["archive"], args.controller, **options)
        if result.get("confident"):
            samples.append(result)
        print(json.dumps(result), flush=True)
        if result["status"] == "stopped":
            print("Benchmark stopped by the operator", file=sys.stderr)
            return 130
        successes += int(result["success"])
    print(f"{successes}/{args.repeat * len(names)} passed in {room['name']}", file=sys.stderr)
    if args.command == "localize":
        print(f"{len(samples)}/{args.repeat} declared confidence", file=sys.stderr)
        if samples:
            for field in (
                "time_to_confidence_s",
                "position_error_m",
                "heading_error_deg",
            ):
                print(
                    f"Mean {field} = {sum(r[field] for r in samples) / len(samples):.3f}",
                    file=sys.stderr,
                )
    return 0 if successes == args.repeat * len(names) else 1


if __name__ == "__main__":
    sys.exit(main())
