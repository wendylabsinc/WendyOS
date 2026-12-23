"""Simulation-only placement, exploration and independent localization scoring."""

import json
import math
import multiprocessing
import random
import time
from pathlib import Path

import mujoco
from robot_profile import ROBOT, SEARCH_PROFILE, SPAWN_HEIGHT


def options(room, data):
    capture = data.get("record_observations", False)
    if type(capture) is not bool:
        raise ValueError("record_observations must be boolean")
    seed = data.get("seed", 0)
    if type(seed) is not int or not 0 <= seed <= 2**31 - 1:
        raise ValueError("Seed must be an integer from 0 to 2147483647")
    strategy = data.get("strategy", "stationary")
    if strategy not in ("stationary", "adaptive-viewpoint", "viewpoints", "explore", "scan"):
        raise ValueError(
            "Select stationary, prescribed-viewpoint or full-cycle observations"
        )
    backend = data.get("backend", "demo")
    if backend not in ("demo", "native"):
        raise ValueError("Select demo or native localization")
    if strategy in ("explore", "scan") and backend != "native":
        raise ValueError(
            "The full localization cycle uses the WendyOS twin implementation"
        )
    if data.get("destination"):
        raise ValueError("The standard localization benchmark scores the declared pose")
    noise = data.get("noise", "baseline")
    if noise not in ("baseline", "mild", "moderate"):
        raise ValueError("Select baseline, mild or moderate sensor noise")
    noise_seed = data.get("noise_seed", seed)
    if type(noise_seed) is not int or not 0 <= noise_seed <= 2**31 - 1:
        raise ValueError("Noise seed must be an integer from 0 to 2147483647")
    placement = data.get(
        "placement", "manual" if data.get("cell") is not None else "auto"
    )
    if placement not in ("auto", "random", "manual"):
        raise ValueError("Select automatic, seeded random or manual placement")
    planned = None
    if placement == "auto":
        from spawn_setup import candidates

        planned = candidates(room, strategy, seed, SEARCH_PROFILE)
        cell, angle = planned[0]["cell"], planned[0]["heading_deg"]
    else:
        rng = random.Random(seed)
        cell = data.get("cell")
        if cell is None and placement == "random":
            cell = rng.choice(room["cells"])
        if (
            not isinstance(cell, list)
            or len(cell) != 2
            or any(type(v) is not int for v in cell)
            or cell not in room["cells"]
        ):
            raise ValueError("Select a walkable floor cell")
        angle = data.get("heading_deg")
        if angle is None:
            angle = rng.uniform(-180, 180)
        if (
            type(angle) not in (int, float)
            or not math.isfinite(angle)
            or abs(angle) > 180
        ):
            raise ValueError("Heading must be between −180 and 180 degrees")
    from transport_faults import validate as validate_transport
    transport = validate_transport(data.get("transport", {}))
    speed_scale = data.get("speed_scale", 1.0)
    if type(speed_scale) not in (int, float) or not math.isfinite(speed_scale) or not .25 <= speed_scale <= 1:
        raise ValueError("speed_scale must be between 0.25 and 1, within the existing robot limits")
    from scenario_environment import validate
    environment = validate(data["environment"]) if "environment" in data else {}
    return {
        "record_observations": capture,
        "environment": environment,
        "transport": transport,
        "speed_scale": speed_scale,
        "seed": seed,
        "cell": cell,
        "heading_deg": angle,
        "strategy": strategy,
        "destination": None,
        "backend": backend,
        "noise": noise,
        "noise_seed": noise_seed,
        "placement": placement,
        "spawn_candidates": planned,
    }


def publish_result(runtime, record):
    fields = (
        "id",
        "backend",
        "noise",
        "transport",
        "speed_scale",
        "sensor_transport",
        "command_transport",
        "environment",
        "estimator_revision",
        "standard_status",
        "motion_trial",
        "motion_cycle",
        "preparation",
        "strategy",
        "epoch",
        "status",
        "phase",
        "estimate",
        "match",
        "confident",
        "searches",
        "explorations",
        "time_to_confidence_s",
        "wall_time_to_confidence_s",
        "position_error_m",
        "heading_error_deg",
        "goal_error_m",
        "success",
        "error",
    )
    # Publish a new immutable report. The live record may advance on another thread.
    runtime.localization_result = (
        time.time_ns(),
        {k: record[k] for k in fields if k in record},
    )


class PreparationError(ValueError):
    pass


def run(bench, record, config):
    from scenario_environment import environment
    try:
        with environment(bench, record, config):
            return run_environment(bench, record, config)
    except PreparationError:
        record["failure_kind"] = "setup_failed"
        record.setdefault("preparation", {})["status"] = "setup_invalid"
        raise


def run_environment(bench, record, config):
    planned = (config.get("spawn_candidates") if config["placement"] == "auto" else None) or [
        {"cell": config["cell"], "heading_deg": config["heading_deg"]}
    ]
    record["preparation"] = {
        "placement": config["placement"],
        "attempts": [],
        "ready": False,
        "status": "checking",
    }
    for index, pose in enumerate(planned):
        if bench.cancel.is_set():
            raise ValueError("Localization stopped")
        attempt = {**pose, "number": index + 1}
        record["preparation"]["attempts"].append(attempt)
        from episode_trace import EpisodeTrace
        trace = EpisodeTrace(bench.storage, record["id"], index + 1,
                             capture_clouds=config.get("record_observations", False)) if config["strategy"] in ("explore", "scan") else None
        if trace:
            trace.record("attempt_begin", configuration=config, selected_pose=pose)
        try:
            return run_placed(bench, record, {**config, **pose}, attempt, trace)
        except PreparationError as exc:
            if trace:
                trace.record("preparation_error", error=str(exc))
            attempt.update(ready=False, status="setup_invalid", reason=str(exc))
            if index == len(planned) - 1:
                label = ("Automatic setup could not verify a clear starting pose: " if config["placement"] == "auto"
                         else "The requested starting pose could not pass starting-position verification: ")
                raise PreparationError(
                    label + str(exc)
                ) from exc

        finally:
            if trace:
                trace.record("attempt_end", preparation=attempt)
                record.setdefault("trajectory_traces", []).append(trace.close())
                record.setdefault("paired_cloud_artifacts", []).extend(trace.cloud_artifacts)


def run_placed(bench, record, config, attempt, trace=None):
    from room_lidar import PATTERN
    from sensor_noise import SensorNoise

    exploring = config["strategy"] in ("explore", "scan")
    if exploring:
        from native_search import matcher_process
    elif config["backend"] == "demo":
        from localize import matcher_process
    else:
        from native_localize import matcher_process

    rt = bench.runtime
    room = bench.room
    if config.get("environment") or config["placement"] == "manual":
        from scenario_environment import changed_room
        from spawn_setup import rectangle_clear
        world = changed_room(room, config["environment"], config["seed"])[0] if config.get("environment") else room
        if not rectangle_clear(world, *(v * room["step"] for v in config["cell"]),
                               math.radians(config["heading_deg"]),
                               SEARCH_PROFILE["half_length"], SEARCH_PROFILE["half_width"], SEARCH_PROFILE["body_top"]):
            message = ("The fixed starting pose overlaps an obstacle or leaves the mapped floor" if config["placement"] == "manual"
                       else "Changed furniture overlaps the fixed starting pose")
            raise PreparationError(message)
    x, y = [i * room["step"] for i in config["cell"]]
    yaw = math.radians(config["heading_deg"])
    with bench.lock, rt.observation_lock, rt.lock:
        if bench.cancel.is_set() or rt.sim.owner is not None:
            raise ValueError("Localization start revoked or robot in use")
        rt.reset()
        sim = rt.sim
        sim.set_locomotion_profile(
            "unitree-mjlab-29dof" if exploring and ROBOT == "g1" else "stock"
        )
        sim.data.qpos[:7] = [
            x,
            y,
            SPAWN_HEIGHT,
            math.cos(yaw / 2),
            0,
            0,
            math.sin(yaw / 2),
        ]
        mujoco.mj_forward(sim.model, sim.data)
        bench.restore()
        rt.sensor_noise = SensorNoise(config["noise"], config["noise_seed"])
        token = sim.arm()
        sim.command_velocity(0.0, 0.0, 0.0, token)
        began = sim.data.time
        wall = time.monotonic()
        boundary = time.time()
        epoch = sim.epoch
        if trace:
            trace.bind(epoch)
            rt.trajectory_trace = trace
            trace.record("simulation_reset", sim_time_s=began, spawn_pose=[x, y, yaw],
                         boundary_wall_unix_s=boundary, boundary_monotonic_s=wall,
                         locomotion_profile=sim.locomotion_profile)
    preparing = config["placement"] in ("auto", "manual") and exploring
    score_start = 0.0
    score_boundary = boundary
    readiness_count = 0
    readiness_stamp = 0.0
    process = pipe = motion = cycle = None
    truth_history = []
    sources = json.loads(
        Path(__file__).with_name("localization_sources.json").read_text()
    )
    record.update(
        phase="Checking starting position" if preparing else "Collecting sensors",
        transport=config.get("transport", {}),
        speed_scale=config.get("speed_scale", 1.0),
        backend=config["backend"],
        estimator_revision=sources[config["backend"]]["revision"],
        estimator_sources=sources[config["backend"]],
        noise=rt.sensor_noise.manifest,
        lidar_pattern=PATTERN,
        locomotion_profile=sim.locomotion_profile,
        locomotion=sim.locomotion_provenance()
        if hasattr(sim, "locomotion_provenance")
        else {"profile": "stock"},
        epoch=epoch,
        seed=config["seed"],
        strategy=config["strategy"],
        destination=None,
        confident=False,
    )
    publish_result(rt, record)
    try:
        ctx = multiprocessing.get_context("spawn")
        pipe, child = ctx.Pipe()
        process = ctx.Process(
            target=matcher_process,
            args=(
                child,
                {
                    **{
                        k: room[k]
                        for k in ("name", "archive", "revision", "boxes", "floors")
                    },
                    "search_explore": config["strategy"] == "explore",
                    "prepare_start": preparing,
                },
                record["id"],
                boundary,
                config,
            ),
            daemon=True,
        )
        process.start()
        child.close()
        if config["strategy"] in ("viewpoints", "adaptive-viewpoint"):
            from motion_trial import ViewpointTrial

            motion = ViewpointTrial(record["id"], boundary, config["backend"], record, config)

        def drive(vx, vy, wz, *, expires_at=None):
            with rt.lock:
                if bench.cancel.is_set() or sim.epoch != epoch:
                    raise ValueError("Localization motion authority revoked")
                if expires_at is None:
                    sim.command_velocity(vx, vy, wz, token)
                else:
                    sim.command_velocity(vx, vy, wz, token, expires_at=expires_at)
                if trace:
                    trace.record("command_applied", sample_epoch=sim.epoch, sim_time_s=float(sim.data.time),
                                 commanded_body_velocity=[vx, vy, wz], applied_body_velocity=sim.applied_command.tolist())

        from transport_faults import CommandTransport, validate as validate_transport
        command_transport = CommandTransport(drive, validate_transport(config.get("transport", {})),
                                             config["seed"], config.get("speed_scale", 1.0),
                                             leased_drive=drive if ROBOT == "g1" else None)
        record["command_transport"] = command_transport.queue.stats
        delayed_drive = command_transport.send
        if exploring:
            from search_motion import SearchMotion

            cycle = SearchMotion(delayed_drive, record, transport=command_transport)
            record["motion_cycle"].update(
                runtime="native-localizer --search",
                strategy=config["strategy"],
                start_requested=not preparing,
                status_history=[],
            )
        heartbeat = 0.0
        while True:
            if bench.cancel.wait(0.018):
                raise ValueError("Localization stopped")
            with rt.lock:
                sim._require_owner(token)
                if sim.epoch != epoch or sim.mode not in ("moving", "standing"):
                    raise ValueError("Episode changed or robot lost posture")
                elapsed = sim.data.time - began
                if trace:
                    trace.record("control_sample", sample_epoch=sim.epoch, sim_time_s=float(sim.data.time),
                                 commanded_body_velocity=sim.command.tolist(), applied_body_velocity=sim.applied_command.tolist(),
                                 base_position_world=sim.data.qpos[:3].tolist(), quaternion_wxyz=sim.data.qpos[3:7].tolist(),
                                 gait_phase=getattr(sim.policy, "phase", None), policy_updates=getattr(sim.policy, "updates", None))
                truth_history.append(
                    (time.time(), elapsed, [*sim.data.qpos[:2].tolist(), sim.yaw()])
                )
            if elapsed > (310 if exploring else 45) or time.monotonic() - wall > (
                310 if exploring else 90
            ):
                raise ValueError(
                    "Standard localizer did not declare within the episode budget"
                )
            if preparing and (elapsed > 8 or time.monotonic() - wall > 12):
                raise PreparationError(
                    attempt.get("reason", "Fresh sensor clearance was not available")
                )
            if motion is not None:
                motion.step(elapsed, delayed_drive, pipe)
            if cycle is not None:
                cycle.tick()
                if time.monotonic() - heartbeat >= 0.15:
                    pipe.send({"heartbeat": True})
                    heartbeat = time.monotonic()
            command_transport.tick()
            if not pipe.poll():
                if not process.is_alive():
                    raise ValueError("Standard localizer exited")
                continue
            verdict = pipe.recv()
            if "trace_observation" in verdict:
                if trace:
                    trace.record("observation_received", **verdict["trace_observation"])
                continue
            for field in ("sensor_transport", "sensor_diagnostics"):
                if field in verdict:
                    record[field] = verdict[field]
            if cycle is not None and verdict.get("ros_odometry") is not None:
                record["motion_cycle"]["ros_odometry"] = verdict["ros_odometry"]
            if "command" in verdict:
                if cycle is None:
                    raise ValueError(
                        "Motion requested outside the standard search cycle"
                    )
                command = verdict["command"]
                if trace:
                    trace.record("command_received", command=command)
                if preparing and command.get("kind") != "stop":
                    raise ValueError(
                        "Motion requested before starting-position verification"
                    )
                try:
                    cycle.command(command)
                except (ValueError, PermissionError) as exc:
                    pipe.send({"ack": command.get("id"), "error": str(exc)})
                    raise
                pipe.send({"ack": command["id"], "error": ""})
                if trace:
                    trace.record("command_acknowledged", command=command)
                continue
            if "readiness" in verdict:
                readiness = verdict["readiness"]
                if trace:
                    trace.record("native_readiness", readiness=readiness, observed_at=verdict.get("observed_at"))
                attempt["check"] = readiness
                attempt["reason"] = (
                    readiness.get("reason")
                    or readiness.get("discovery_reason")
                    or readiness.get("turn_reason")
                    or "Checking live LiDAR"
                )
                observed = verdict.get("observed_at", 0)
                # Start the standard match from fresh measured geometry. It
                # owns every subsequent clearance decision, including refusal
                # to move. A blocked departure is an episode outcome, not a
                # reason to replace a randomly selected starting pose.
                valid = readiness.get("matching_ready", False)
                fresh = (
                    isinstance(observed, (int, float))
                    and 0 <= time.time() - observed <= 0.5
                    and observed > readiness_stamp
                )
                readiness_count = readiness_count + 1 if valid and fresh else 0
                readiness_stamp = observed
                record["phase"] = "Checking starting position · " + (
                    "sensors ready" if valid else readiness.get("matching_reason") or attempt["reason"]
                )
                publish_result(rt, record)
                if preparing and elapsed >= 1.0 and readiness_count >= 2:
                    attempt.update(
                        ready=True,
                        status="ready",
                        setup_sim_s=elapsed,
                        setup_wall_s=time.monotonic() - wall,
                    )
                    record["preparation"].update(ready=True, status="ready", selected=attempt["number"])
                    score_start, score_boundary = elapsed, time.time()
                    pipe.send({"start": True})
                    if trace:
                        trace.record("autonomous_start_requested", score_start_sim_s=score_start, score_boundary_unix_s=score_boundary)
                    record["motion_cycle"].update(
                        start_requested=True, start_requested_unix_s=time.time()
                    )
                    preparing = False
                    record["phase"] = "Standard cycle · starting"
                continue
            if verdict.get("motion_paused"):
                if motion is not None:
                    motion.paused = True
                continue
            if "error" in verdict:
                raise ValueError(verdict["error"])
            status = verdict["status"]
            if trace:
                trace.record("native_status", robot=status.get("robot"),
                             search={k: v for k, v in (status.get("search") or {}).items() if k != "report"},
                             declared_confident=verdict.get("declared_confident"), observed_at=verdict.get("pose_observed_unix_s"))
            record["standard_status"] = status
            search = status.get("search") or {}
            if cycle is not None and search:
                cycle_record = record["motion_cycle"]
                cycle_record.setdefault("first_native_status_unix_s", time.time())
                transition = {k: search.get(k) for k in ("state", "phase", "message", "turns", "moves")}
                history = cycle_record["status_history"]
                if not history or any(history[-1].get(k) != v for k, v in transition.items()):
                    if len(history) < 1024:
                        history.append({"unix_s": time.time(), **transition})
                    else:
                        cycle_record["dropped_status_transitions"] = cycle_record.get("dropped_status_transitions", 0) + 1
            record["phase"] = (
                ("Standard cycle · " + search.get("phase", "observing"))
                if exploring
                else ("Standard localizer · " + status.get("placement", "waiting"))
            )
            if cycle is not None:
                record["motion_cycle"].update(
                    {k: search.get(k, 0) for k in ("turns", "moves")}
                )
                if status.get("profile"):
                    record["motion_cycle"]["profile"] = status["profile"]
            confidence = status.get("confidence") or {}
            record["match"] = {
                "reason": status.get("reason") or status.get("placement", "waiting"),
                "margin": confidence.get("best", 0) - confidence.get("runner_up", 0),
            }
            if status.get("tall_cells") is not None:
                record["match"]["wall_cells"] = status["tall_cells"]
            pose = status.get("pose")
            if pose:
                record["estimate"] = [pose["x"], pose["y"], pose["yaw_rad"]]
            publish_result(rt, record)
            # Declaration belongs to the unchanged algorithm, including its confirmation policy.
            declared = verdict.get(
                "declared_confident", status.get("walk_alignment", False)
            )
            if (
                declared
                and pose
                and status.get("connected")
                and (motion is None or motion.done)
            ):
                break
            if verdict.get("finished"):
                raise ValueError(
                    status.get("reason")
                    or "Standard localization search finished without a confident pose"
                )
        captured = verdict["captured_unix_s"]
        _, confidence_time, _ = min(
            truth_history, key=lambda row: abs(row[0] - captured)
        )
        observed = verdict.get("pose_observed_unix_s") or captured
        truth_stamp, truth_sim_s, truth = min(truth_history, key=lambda row: abs(row[0] - observed))
        record["scoring_timestamps"] = dict(epoch=epoch, observation_wall_unix_s=observed,
                                           declaration_wall_unix_s=captured, truth_wall_unix_s=truth_stamp,
                                           truth_sim_s=truth_sim_s, truth_pair_skew_s=abs(truth_stamp-observed))
        if trace:
            trace.record("confidence_score_pair", scoring_timestamps=record["scoring_timestamps"], estimate=record["estimate"], truth=truth)
        estimate = record["estimate"]
        error = math.dist(estimate[:2], truth[:2])
        heading = abs(math.degrees(math.remainder(estimate[2] - truth[2], math.tau)))
        accurate = error <= 0.25 and heading <= 10.0
        record.update(
            confident=True,
            localization_passed=accurate,
            time_to_confidence_s=confidence_time - score_start,
            wall_time_to_confidence_s=captured - score_boundary,
            position_error_m=error,
            heading_error_deg=heading,
            estimated_pose=estimate,
            true_pose=truth,
            spawn_pose=[x, y, yaw],
            travel_to_confidence_m=verdict["travel_m"],
            phase="Pose scored" if accurate else "Confident estimate was inaccurate",
        )
        publish_result(rt, record)
        return {"success": accurate}
    except BaseException as exc:
        if trace:
            trace.record("episode_error", error=str(exc), error_type=type(exc).__name__)
        raise
    finally:
        with rt.lock:
            if sim.owner == token:
                sim.release(token)
            if trace:
                trace.record("owner_released", sample_epoch=sim.epoch, sim_time_s=float(sim.data.time),
                             owner_released=sim.owner != token, commanded_body_velocity=sim.command.tolist(),
                             applied_body_velocity=sim.applied_command.tolist())
        if motion is not None:
            motion.close()
        if pipe is not None:
            try:
                pipe.send(None)
            except (BrokenPipeError, OSError):
                pass
        if process is not None and process.pid is not None:
            process.join(timeout=3)
            if process.is_alive():
                process.terminate()
                process.join(timeout=2)
        if pipe is not None:
            pipe.close()
        if trace:
            # Observe settling after authority is released; issue no new commands.
            settle_until = time.monotonic() + .5
            while time.monotonic() < settle_until:
                with rt.lock:
                    if sim.epoch != epoch or sim.owner is not None:
                        break
                    trace.record("post_release_control", sample_epoch=sim.epoch, sim_time_s=float(sim.data.time),
                                 commanded_body_velocity=sim.command.tolist(), applied_body_velocity=sim.applied_command.tolist())
                time.sleep(.02)
            with rt.observation_lock:
                if getattr(rt, "trajectory_trace", None) is trace:
                    rt.trajectory_trace = None
        record["spawn_pose"] = [x, y, yaw]
        from observation_diagnostics import containment
        record["transport_containment"] = containment(record, sim.owner != token)
        record["total_wall_s"] = time.monotonic() - wall
        with rt.lock:
            record["total_sim_s"] = sim.data.time - began
