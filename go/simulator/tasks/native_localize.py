"""Feed ROS observations to WendyOS's unchanged twin surface matcher and tracker."""

import json
import math
import selectors
import subprocess
import time
from pathlib import Path


def matcher_process(pipe, map_data, episode, begin, config=None):
    import rclpy
    from localize_sensors import EpisodeSensors

    sensors = None
    process = None
    selector = selectors.DefaultSelector()
    try:
        rclpy.init()
        sensors = EpisodeSensors(episode, begin, None, config)
        from transport_faults import ReportingPipe
        pipe = ReportingPipe(pipe, sensors)
        process = subprocess.Popen(
            [str(Path(__file__).with_name("native-localizer"))],
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            text=True,
            bufsize=1,
        )
        selector.register(process.stdout, selectors.EVENT_READ)
        process.stdin.write(json.dumps({"room": map_data}) + "\n")
        process.stdin.flush()
        waiting = True
        initialized = False
        last_observation = 0.0
        sent_at = time.monotonic()
        captured = begin
        captured_pose = None
        searches = 0
        paused = False
        pause_acknowledged = False
        resume_after = begin
        while True:
            while pipe.poll():
                command = pipe.recv()
                if command is None:
                    return
                if isinstance(command, dict) and "paused" in command:
                    paused = bool(command["paused"])
                    pause_acknowledged = False
                    if not paused:
                        resume_after = time.time()
            sensors.spin()
            if process.poll() is not None:
                raise RuntimeError("Native twin matcher exited")
            if waiting and selector.select(timeout=0.01):
                line = process.stdout.readline()
                if not line:
                    raise RuntimeError("Native twin matcher closed its output")
                result = json.loads(line)
                waiting = False
                if not initialized:
                    if not result.get("ready"):
                        raise ValueError(result.get("error", "Invalid twin map"))
                    initialized = True
                    continue
                if paused:
                    # The parent waits for acknowledgement before moving. This
                    # observation may enter the native tracker, but cannot end
                    # the episode while a viewpoint change is pending.
                    continue
                estimate = result.get("estimate")
                tracking = result.get("tracking") or {}
                latest = sensors.observation()
                fresh = (
                    latest is not None and 0 <= time.time() - latest["stamp"] <= 0.75
                )
                current_pose = sensors.odom[-1][1] if sensors.odom else None
                same_pose = current_pose is not None and (
                    math.dist(captured_pose[:2], current_pose[:2]) < 0.05
                    and abs(
                        math.remainder(captured_pose[2] - current_pose[2], math.tau)
                    )
                    < 0.05
                )
                rejection = None
                if not fresh:
                    rejection = "Waiting for fresh LiDAR and odometry"
                elif not same_pose:
                    rejection = "Robot moved during matching. Waiting for a stationary observation."
                declared = result["confident"] and rejection is None
                status = {
                    "placement": "placed" if declared else "unsure",
                    "pose": {
                        "x": estimate[0],
                        "y": estimate[1],
                        "yaw_rad": estimate[2],
                    }
                    if estimate and rejection is None
                    else None,
                    "anchor_source": "native-tracker",
                    "confidence": tracking,
                    "native_result": result,
                    "connected": fresh,
                    "reason": rejection
                    or result.get("error")
                    or tracking.get("message"),
                    "observation_rejection": rejection,
                    "searches": searches,
                }
                pipe.send(
                    {
                        "status": status,
                        "declared_confident": declared,
                        "travel_m": sensors.travel,
                        "captured_unix_s": time.time(),
                        "pose_observed_unix_s": captured,
                        "captured_monotonic_s": time.monotonic(),
                    }
                )
            if waiting:
                if time.monotonic() - sent_at > 15:
                    raise RuntimeError(
                        "Native twin matcher exceeded its response budget"
                    )
                continue
            if paused:
                if not pause_acknowledged:
                    pipe.send({"motion_paused": True})
                    pause_acknowledged = True
                time.sleep(0.01)
                continue
            observation = sensors.observation()
            if (
                observation is None
                or not sensors.odom
                or not sensors.odom[-1][4]
                or observation["stamp"] < resume_after
                or observation["stamp"] <= last_observation + 0.5
                or not 0 <= time.time() - observation["stamp"] <= 0.65
            ):
                time.sleep(0.01)
                continue
            last_observation = observation["stamp"]
            captured = observation["stamp"]
            captured_pose = list(observation["odom"])
            request = {
                "points": observation["points"].tolist(),
                "odom": list(observation["odom"]),
                "stamp": observation["stamp"],
                "floor": 0.0,
            }
            process.stdin.write(json.dumps(request) + "\n")
            process.stdin.flush()
            searches += 1
            waiting = True
            sent_at = time.monotonic()
    except (OSError, ValueError, RuntimeError, EOFError) as exc:
        try:
            pipe.send({"error": str(exc)})
        except (BrokenPipeError, EOFError):
            pass
    finally:
        selector.close()
        if process is not None:
            process.terminate()
            try:
                process.wait(timeout=2)
            except subprocess.TimeoutExpired:
                process.kill()
                process.wait()
        if sensors is not None:
            sensors.close()
        if rclpy.ok():
            rclpy.shutdown()
        pipe.close()
