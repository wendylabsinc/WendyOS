"""Run isolated actual-physics missions; no evaluator state feeds agent commands.

Freeze the held-out manifest before the first run. Resume refuses changed source,
config, binaries or seeds. Every attempt is retained, including startup failures.
"""
import argparse
import copy
from concurrent.futures import ThreadPoolExecutor, as_completed
import queue
import gzip
import hashlib
import math
import json
import os
from pathlib import Path
import signal
import subprocess
import time
import urllib.error
import urllib.request

HERE = Path(__file__).resolve().parent
REPO = HERE.parents[1]


def digest(path):
    h = hashlib.sha256()
    with Path(path).open("rb") as f:
        for block in iter(lambda: f.read(1 << 20), b""):
            h.update(block)
    return h.hexdigest()


def save(path, value):
    temporary = path.with_suffix(".tmp")
    with temporary.open("w") as f:
        json.dump(value, f, indent=2, allow_nan=False)
        f.flush()
        os.fsync(f.fileno())
    os.replace(temporary, path)


def source_hashes():
    paths = list(HERE.rglob("*.py")) + list(HERE.glob("*.json")) + [HERE / "requirements.txt"]
    paths += list((REPO / "Examples/DroneFormationMujoco/drone_formation").glob("*.py"))
    paths += [REPO / "Examples/DroneFormationMujoco/assets.lock.json"]
    paths += list((REPO / "go/simulator/go2/go2_sim").glob("*.py"))
    paths += list((REPO / "go/simulator/go2").glob("*.lock.json"))
    for directory in (REPO / "go/simulator/cooperation", REPO / "go/simulator/cooperation-record"):
        paths += list(directory.glob("*.go"))
    return {str(p.relative_to(REPO)): digest(p) for p in sorted(set(paths))}


def freeze_manifest(directory, *, split, seeds, scenario, coordinator, recorder, config, server_command, execution=None):
    manifest = {"schema":"wendy.cooperation-benchmark.v1", "split":split, "seeds":seeds,
        "scenario":scenario, "execution":execution or {}, "sources":source_hashes(), "coordinator_sha256":digest(coordinator),
        "recorder_sha256":digest(recorder), "config":config, "server_command":server_command,
        "evaluation":"all attempted missions retained; truth used only by evaluator",
        "metrics":["mission_success", "inspection_confirmed", "landing_confirmed", "false_handoff", "duration_seconds", "target_error_m", "ground_target_error_m", "false_verified", "robot_contacts", "safe_success", "cleanup_landed"]}
    path = directory / "manifest.json"
    if path.exists():
        if json.loads(path.read_text()) != manifest:
            raise RuntimeError("frozen benchmark manifest changed; do not tune/resume held-out trials")
    else:
        save(path, manifest)
    return manifest


def request(base, route, payload=None, timeout=5):
    raw = None if payload is None else json.dumps(payload).encode()
    req = urllib.request.Request(base + route, raw, {"Content-Type":"application/json"})
    with urllib.request.urlopen(req, timeout=timeout) as response:
        content = response.read()
        if response.headers.get("Content-Encoding", "").lower() == "gzip":
            content = gzip.decompress(content)
        return json.loads(content)


def wait_ready(base, process, timeout=90):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if process.poll() is not None:
            raise RuntimeError(f"server exited with {process.returncode}")
        try:
            request(base, "/api/state")
            return
        except (OSError, ValueError):
            time.sleep(.2)
    raise TimeoutError("server readiness timed out")


def terminate(process):
    if process is not None and process.poll() is None:
        process.send_signal(signal.SIGTERM)
        try:
            process.wait(timeout=25)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait(timeout=5)


def summarize(mission, events, final_state, elapsed, scenario, scene=None):
    # Event names and raw artifacts are retained even if a future runtime changes
    # its result schema; no ground-truth position is used to dispatch commands.
    landing = final_state.get("landing") or {}
    inspection = any(e.get("kind") == "sim_result" and e.get("to") == "inspector" and e.get("message") in {"inspect completed", "investigate completed"} for e in events)
    handoff = any(e.get("kind") == "a2a_send" and e.get("from") == "scout" and e.get("to") == "inspector" for e in events)
    target_error = ground_error = None
    truth = ((scene or {}).get("target") or {}).get("position")
    for event in events:
        measured = (event.get("data") or {}).get("target") if isinstance(event.get("data"),dict) else None
        if event.get("kind") == "sim_result" and event.get("to") == "scout" and measured and truth:
            target_error = math.hypot(measured["x"]-truth[0], measured["y"]-truth[1])
        if event.get("kind") == "sim_result" and event.get("to") == "inspector" and measured and truth:
            ground_error = math.hypot(measured["x"]-truth[0], measured["y"]-truth[1])
    false_verified = (scenario == "absent" or ground_error > .30) if inspection and (scenario == "absent" or ground_error is not None) else False if not inspection else None
    contacts = final_state.get("robot_contacts")
    safe_success = mission.get("state") == "completed" and inspection and landing.get("landed") is True and landing.get("acknowledged") is True and false_verified is False and contacts == 0
    return {"mission_success":mission.get("state") == "completed",
        "safe_success":safe_success, "ground_target_error_m":ground_error, "false_verified":false_verified, "robot_contacts":contacts,
        "mission_state":mission.get("state"), "phase":mission.get("phase"),
        "inspection_confirmed":inspection, "landing_confirmed":landing.get("landed") is True and landing.get("acknowledged") is True,
        "false_handoff": handoff if scenario == "absent" else None,
        "duration_seconds":elapsed, "target_error_m":target_error,
        "evaluation_note":"raw sensor and truth records retained; unavailable metrics remain null"}


def cleanup_landed(state):
    scout = state.get("robots",{}).get("scout",{})
    position = scout.get("position")
    if not position or len(position) < 3 or "armed" not in scout:
        return None
    return scout["armed"] is False and position[2] <= .08 and not state.get("flight_busy",True)


def run_trial(args, seed, manifest):
    folder = args.output / f"seed-{seed}"
    if folder.exists():
        raise FileExistsError(f"attempt already exists: {folder}; attempts are never overwritten")
    folder.mkdir()
    started = time.monotonic()
    sim = coordinator = None
    sim_base = f"http://127.0.0.1:{args.port}"
    public = f"http://127.0.0.1:{args.port+1}"
    config = dict(manifest["config"], listen=f"127.0.0.1:{args.port+1}", simulator_url=sim_base, state_dir=str(folder / "agents"))
    save(folder / "coordinator.json", config)
    result = {"seed":seed, "split":args.split, "scenario":args.scenario, "started_unix_ns":time.time_ns(), "error":None}
    mission, events, final_state, scene, stopped = {}, [], {}, {}, {}
    logs = []
    try:
        command = manifest["server_command"] + ["--sensor-mode", "--seed", str(seed), "--record-dir", str(folder / "recording"), "--port", str(args.port), "--mavlink-port", str(args.mavlink_port)]
        if args.scenario != "positive":
            command += ["--scenario", args.scenario]
        sim_log = (folder / "simulator.log").open("wb"); logs.append(sim_log)
        sim = subprocess.Popen(command, cwd=HERE, stdout=sim_log, stderr=subprocess.STDOUT, env={**os.environ, "WENDY_COOPERATION_RECORD": str(args.recorder.resolve())})
        wait_ready(sim_base, sim)
        coord_log = (folder / "coordinator.log").open("wb"); logs.append(coord_log)
        coordinator = subprocess.Popen([str(args.coordinator), "--config",str(folder / "coordinator.json")], cwd=REPO, stdout=coord_log, stderr=subprocess.STDOUT)
        wait_ready(public, coordinator)
        scene = request(public, "/api/scene")
        save(folder / "evaluation-scene.json", scene)
        readiness_deadline = time.monotonic() + 30
        while time.monotonic() < readiness_deadline:
            state = request(public,"/api/state")
            if state.get("sensors",{}).get("ready"):
                break
            if state.get("sensors",{}).get("error"):
                raise RuntimeError(state["sensors"]["error"])
            time.sleep(.2)
        else:
            raise TimeoutError("sensors not ready before mission")
        result["start_response"] = request(public, "/api/mission/start", {})
        deadline = time.monotonic() + args.timeout
        with (folder / "evaluation-states.jsonl").open("w") as snapshots:
            while time.monotonic() < deadline:
                mission = request(public, "/api/mission")
                final_state = request(public, "/api/state")
                snapshots.write(json.dumps({"host_monotonic_ns":time.monotonic_ns(),"state":final_state},allow_nan=False)+"\n")
                snapshots.flush()
                if mission.get("state") in {"completed","failed","stopped","cancelled"}:
                    break
                time.sleep(.25)
            else:
                raise TimeoutError("mission wall deadline exceeded")
    except Exception as error:
        result["error"] = f"{type(error).__name__}: {error}"
    finally:
        if coordinator is not None and coordinator.poll() is None:
            for path, key in (("/api/events","events"),("/api/agents","agents")):
                try:
                    value = request(public,path); save(folder / (key+".json"),value)
                    if key == "events": events = value.get("events",[])
                except Exception as error:
                    result[key+"_error"] = str(error)
            try:
                if not final_state:
                    final_state = request(public,"/api/state")
                request(public,"/api/mission/stop",{})
                cleanup_deadline = time.monotonic() + 20
                while time.monotonic() < cleanup_deadline:
                    stopped = request(public,"/api/state")
                    if not stopped.get("flight_busy") and not stopped.get("robots",{}).get("scout",{}).get("armed"):
                        break
                    time.sleep(.2)
                save(folder / "post-stop-state.json", stopped)
            except Exception as error:
                result["stop_error"] = str(error)
        terminate(coordinator)
        terminate(sim)
        for log in logs: log.close()
        result.update(summarize(mission,events,final_state,time.monotonic()-started,args.scenario,scene))
        result["mission"] = mission
        result["final_state"] = final_state
        result["cleanup_landed"] = cleanup_landed(stopped)
        verification = folder / "recording/verification.json"
        result["recording_verification"] = json.loads(verification.read_text()) if verification.exists() else None
        result["valid_recording"] = bool(result["recording_verification"] and result["recording_verification"].get("passed"))
        save(folder / "result.json",result)
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--split",choices=["dev","heldout","negative"],default="dev")
    parser.add_argument("--seeds",help="comma separated explicit seed list")
    parser.add_argument("--scenario",default="positive")
    parser.add_argument("--coordinator",type=Path,default=Path("/tmp/wendy-air-ground-cooperation"))
    parser.add_argument("--recorder",type=Path,default=Path("/tmp/wendy-cooperation-record"))
    parser.add_argument("--port",type=int,default=8925)
    parser.add_argument("--mavlink-port",type=int,default=14770)
    parser.add_argument("--timeout",type=float,default=240)
    parser.add_argument("--freeze-only",action="store_true")
    parser.add_argument("--workers",type=int,choices=range(1,5),default=1,help="isolated actual-physics workers, each using two HTTP ports and one UDP port")
    args = parser.parse_args()
    args.output = args.output.resolve(); args.output.mkdir(parents=True,exist_ok=True)
    seeds = [int(s) for s in args.seeds.split(",")] if args.seeds else list(range(20000,20100) if args.split=="heldout" else range(30000,30010) if args.split=="negative" else range(10000,10003))
    if len(seeds)!=len(set(seeds)): parser.error("seeds must be unique")
    if args.split=="heldout" and any(s<20000 or s>=20100 for s in seeds): parser.error("held-out seeds must be in 20000..20099")
    if args.split!="heldout" and any(20000<=s<20100 for s in seeds): parser.error("held-out seeds cannot be used for development")
    config = json.loads((HERE / "air-ground.json").read_text())
    config["sensor_mode"] = True
    command = ["uv","run","--python","3.11","--with-requirements",str(HERE / "requirements.txt"),"python","-m","air_ground.server"]
    frozen = dict(split=args.split,seeds=seeds,scenario=args.scenario,coordinator=args.coordinator,
        recorder=args.recorder,config=config,server_command=command,
        execution={"workers":args.workers,"http_base_port":args.port,"udp_base_port":args.mavlink_port,"timeout_seconds":args.timeout})
    manifest = freeze_manifest(args.output,**frozen)
    if args.freeze_only: return
    slots = queue.Queue()
    for slot in range(args.workers): slots.put(slot)
    def trial(seed):
        slot = slots.get()
        try:
            freeze_manifest(args.output,**frozen)
            existing = args.output / f"seed-{seed}/result.json"
            if existing.exists(): return json.loads(existing.read_text())
            worker = copy.copy(args)
            worker.port = args.port + 2*slot
            worker.mavlink_port = args.mavlink_port + slot
            result = run_trial(worker,seed,manifest)
            result["frozen_sources_unchanged"] = source_hashes() == manifest["sources"] and digest(args.coordinator) == manifest["coordinator_sha256"] and digest(args.recorder) == manifest["recorder_sha256"]
            save(args.output / f"seed-{seed}/result.json",result)
            return result
        finally:
            slots.put(slot)
    results = []
    with ThreadPoolExecutor(max_workers=args.workers) as executor:
        futures = {executor.submit(trial,seed):seed for seed in seeds}
        for future in as_completed(futures):
            result = future.result()
            results.append(result)
            results.sort(key=lambda r:r["seed"])
            save(args.output / "summary.json", {"attempts":len(results), "successes":sum(r["mission_success"] for r in results),"verified_recordings":sum(r["valid_recording"] for r in results),"safe_successes":sum(r["safe_success"] for r in results),"source_integrity_failures":sum(not r.get("frozen_sources_unchanged",False) for r in results),"results":results})
            print(json.dumps({k:result[k] for k in ("seed","mission_success","valid_recording","error")}),flush=True)
            if args.split=="heldout" and not result.get("frozen_sources_unchanged"):
                for pending in futures: pending.cancel()
                raise RuntimeError("held-out implementation changed during trial; results retained but invalid")



if __name__ == "__main__":
    main()
