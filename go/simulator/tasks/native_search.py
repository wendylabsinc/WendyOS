"""ROS and actuator transport for the WendyOS twin localization search runtime."""

import base64
import json
import os
import selectors
import subprocess
import time
from collections import deque
from pathlib import Path

import numpy as np

from robot_profile import SEARCH_PROFILE



def encoded(message):
    return json.dumps(message, allow_nan=False, separators=(",", ":")).encode() + b"\n"


def matcher_process(pipe, map_data, episode, begin, config=None):
    import rclpy
    from localize_sensors import EpisodeSensors

    sensors = None
    process = None
    selector = selectors.DefaultSelector()
    commands = deque()
    pending_observation = None
    pending_odometry = deque()
    last_sensor_type = None
    writing = b""
    write_offset = 0
    watching_write = False
    received = bytearray()
    last_stamp = 0.0
    last_heartbeat = time.monotonic()
    try:
        rclpy.init()
        sensors = EpisodeSensors(episode, begin, None, config, stream_odometry=SEARCH_PROFILE.get("g1_tracking", False))
        from transport_faults import ReportingPipe
        pipe = ReportingPipe(pipe, sensors)
        process = subprocess.Popen(
            [str(Path(__file__).with_name("native-localizer")), "--search"],
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            bufsize=0,
        )
        os.set_blocking(process.stdin.fileno(), False)
        os.set_blocking(process.stdout.fileno(), False)
        selector.register(process.stdout, selectors.EVENT_READ)
        commands.append(
            encoded(
                {
                    "type": "init",
                    "room": map_data,
                    "explore": map_data.get("search_explore", True),
                    "defer_start": bool(map_data.get("prepare_start", False)),
                    "profile": SEARCH_PROFILE,
                }
            )
        )
        ready = False
        while True:
            while pipe.poll():
                request = pipe.recv()
                if request is None:
                    return
                if request.get("heartbeat"):
                    last_heartbeat = time.monotonic()
                    commands.append(encoded({"type": "heartbeat"}))
                if request.get("start"):
                    commands.append(encoded({"type": "start"}))
                if "ack" in request:
                    commands.append(
                        encoded(
                            {
                                "type": "ack",
                                "id": request["ack"],
                                "error": request.get("error", ""),
                            }
                        )
                    )
            if time.monotonic() - last_heartbeat > 0.5:
                raise RuntimeError("The simulator's search heartbeat expired")
            if process.poll() is not None:
                raise RuntimeError("Native localization search process exited")
            sensors.spin()
            if SEARCH_PROFILE.get("g1_tracking"):
                for pose in sensors.odometry_observations():
                    if len(pending_odometry) >= 128:
                        raise RuntimeError("Native search cannot keep up with odometry")
                    # Preserve intermediate tilt, jumps and repeated/backward
                    # captures so the standard continuity guards see them.
                    pending_odometry.append(encoded({"type": "odometry", **pose}))
            observation = sensors.observation()
            if ready and observation is not None and observation["stamp"] > last_stamp:
                last_stamp = observation["stamp"]
                if observation.get("trace_observation"):
                    pipe.send({"trace_observation": observation["trace_observation"]})
                pending_observation = encoded(
                    {
                        "type": "cloud" if SEARCH_PROFILE.get("g1_tracking") else "observation",
                        "points_f32": base64.b64encode(
                            np.asarray(observation["points"], dtype="<f4").tobytes()
                        ).decode("ascii"),
                        "odom": observation["odom"],
                        "height": observation["height"],
                        "up": observation["up"],
                        "stamp": observation["stamp"],
                        "neutral": observation["neutral"],
                    }
                )
            if not writing:
                if commands:
                    writing = commands.popleft()
                elif ready and pending_odometry and (pending_observation is None or last_sensor_type != "odometry"):
                    writing = pending_odometry.popleft()
                    last_sensor_type = "odometry"
                elif pending_observation is not None:
                    writing, pending_observation = pending_observation, None
                    last_sensor_type = "cloud"
                write_offset = 0
            if writing:
                while write_offset < len(writing):
                    try:
                        write_offset += os.write(
                            process.stdin.fileno(), writing[write_offset:]
                        )
                    except BlockingIOError:
                        break
                if write_offset == len(writing):
                    writing = b""
            if writing and not watching_write:
                selector.register(process.stdin, selectors.EVENT_WRITE)
                watching_write = True
            elif not writing and watching_write:
                selector.unregister(process.stdin)
                watching_write = False
            if len(commands) > 64:
                raise RuntimeError(
                    "Native search input stopped accepting control messages"
                )
            for key, events in selector.select(timeout=0.005):
                if events & selectors.EVENT_WRITE:
                    continue
                chunk = os.read(key.fd, 65536)
                if not chunk:
                    raise RuntimeError("Native localization search closed its output")
                received.extend(chunk)
                if len(received) > 8 * 1024 * 1024:
                    raise RuntimeError(
                        "Native localization search output exceeded its message limit"
                    )
                while b"\n" in received:
                    line, _, remainder = received.partition(b"\n")
                    received = bytearray(remainder)
                    message = json.loads(line)
                    kind = message.get("type")
                    if kind == "ready":
                        ready = True
                    elif kind == "readiness":
                        pipe.send(
                            {
                                "readiness": message["readiness"],
                                "observed_at": message.get("observed_at"),
                                "ros_odometry": sensors.odometry_report(),
                            }
                        )
                    elif kind == "command":
                        pipe.send(
                            {
                                "command": {
                                    k: v for k, v in message.items() if k != "type"
                                }
                            }
                        )
                    elif kind == "error":
                        raise RuntimeError(
                            message.get("error")
                            or message.get("message", "Native search failed")
                        )
                    elif kind == "status":
                        estimate = message.get("estimate")
                        search = message.get("search") or {}
                        robot = message.get("robot") or {}
                        declared = bool(message.get("declared_confident"))
                        status = {
                            "placement": "placed"
                            if declared
                            else search.get("state", "searching"),
                            "pose": {
                                "x": estimate[0],
                                "y": estimate[1],
                                "yaw_rad": estimate[2],
                            }
                            if estimate
                            else None,
                            "anchor_source": "native-search",
                            "connected": bool(
                                robot.get(
                                    "MeasurementsReady",
                                    robot.get("measurementsReady", False),
                                )
                            ),
                            "reason": search.get("message"),
                            "search": search,
                            "robot": robot,
                            "profile": message.get("profile", SEARCH_PROFILE),
                        }
                        pipe.send(
                            {
                                "status": status,
                                "declared_confident": declared,
                                "finished": bool(message.get("finished")),
                                "travel_m": sensors.travel,
                                "ros_odometry": sensors.odometry_report(),
                                "captured_unix_s": (
                                    message.get("declared_at") or time.time()
                                )
                                if declared
                                else time.time(),
                                "pose_observed_unix_s": message.get("observed_at"),
                                "captured_monotonic_s": time.monotonic(),
                            }
                        )
    except (OSError, ValueError, RuntimeError, EOFError, KeyError, TypeError) as exc:
        try:
            pipe.send({"error": str(exc), "ros_odometry": sensors.odometry_report() if sensors is not None else None})
        except (BrokenPipeError, EOFError, OSError):
            pass
    finally:
        selector.close()
        if process is not None:
            # Parent owns the actuator lease and releases it on worker exit.
            # Request normal runtime cancellation, then bound process cleanup.
            try:
                if not writing:
                    os.write(process.stdin.fileno(), encoded({"type": "stop"}))
            except (OSError, ValueError):
                pass
            process.terminate()
            try:
                process.wait(timeout=1)
            except subprocess.TimeoutExpired:
                process.kill()
                process.wait()
        if sensors is not None:
            sensors.close()
        if rclpy.ok():
            rclpy.shutdown()
        pipe.close()
