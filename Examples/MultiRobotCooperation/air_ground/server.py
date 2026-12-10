"""Outdoor air-to-ground fixture using A2A tasks and an external MAVLink client."""
import argparse
import copy
import hashlib
from http.server import ThreadingHTTPServer
import json
import math
import os
from pathlib import Path
import signal
import threading
import time
import uuid

import mujoco
import numpy as np

from ground.server import Handler, Runtime
from .flight import FlightCancelled, FlightClient
from .physics import World

PAD = [-2., -1., 1.4]
SURVEY = [[-1., -1., 1.4], [.5, -1., 1.4], [1.8, -.4, 1.4]]


class AirGroundRuntime(Runtime):
    def __init__(self, world=None):
        self.flight_thread = None
        self.flight_cancel = threading.Event()
        self.land_requested = threading.Event()
        self.flight_task = self.land_task = None
        self.detection = self.landing_report = self.flight_error = None
        self.flight_phase = "parked"
        self.flight_deadline = 0.
        super().__init__(world or World())

    def flight_busy(self):
        return bool(self.flight_thread and self.flight_thread.is_alive())

    def require_grounded(self):
        scout = self.world.snapshot()["robots"]["scout"]
        if self.flight_busy() or scout["armed"] or scout["position"][2] > .08:
            raise ValueError("wait for scout landing and disarm before Start or Reset")

    def start_mission(self):
        with self.lock:
            self.require_grounded()
            result = super().start_mission()
            self.detection = self.landing_report = self.flight_error = None
            self.flight_phase = "parked"
            return result

    def reset(self):
        with self.lock:
            self.require_grounded()
            result = super().reset()
            self.detection = self.landing_report = self.flight_error = None
            self.flight_phase = "parked"
            return result

    def stop(self):
        with self.lock:
            self.flight_cancel.set()
            result = super().stop()
            result["air_cleanup"] = "landing" if self.flight_busy() else "idle"
            return result

    def cancel(self, robot, identity):
        with self.lock:
            task = self.task(robot, identity)
            if robot == "scout" and task["state"] == "running":
                self.flight_cancel.set()
            return super().cancel(robot, identity)

    def submit(self, robot, payload):
        if robot != "scout":
            return super().submit(robot, payload)
        with self.lock:
            if not isinstance(payload, dict):
                raise ValueError("request body must be a JSON object")
            if not self.generation or payload.get("generation") != self.generation:
                raise PermissionError("mission generation expired; Start is required")
            request_id = payload.get("request_id")
            if not isinstance(request_id, str) or not 1 <= len(request_id) <= 200:
                raise ValueError("stable request_id required")
            digest = hashlib.sha256(json.dumps(payload, sort_keys=True, allow_nan=False).encode()).hexdigest()
            key = robot, request_id
            if key in self.requests:
                old_digest, identity = self.requests[key]
                if digest != old_digest:
                    raise ValueError("request_id was reused with different content")
                return {"task_id": identity}
            action = payload.get("action")
            timeout = float(payload.get("timeout_seconds", 90))
            if action not in {"search", "land"}:
                raise ValueError("air scout supports search and land")
            if not math.isfinite(timeout) or not 1 <= timeout <= 180:
                raise ValueError("timeout_seconds must be 1..180")
            if robot in self.active or len(self.tasks) >= 500:
                raise ValueError("scout busy or task history full")
            if action == "search":
                self.require_grounded()
            elif not self.flight_busy() or self.detection is None or self.flight_cancel.is_set():
                raise ValueError("landing task requires this mission's active scout survey")
            identity = str(uuid.uuid4())
            self.tasks[identity] = dict(task_id=identity, robot=robot, action=action, state="running",
                generation=self.generation, started=time.monotonic(), timeout=timeout,
                capture_time_ns=round(self.world.data.time*1e9))
            self.requests[key] = digest, identity
            self.active[robot] = identity
            if action == "search":
                self.flight_cancel = threading.Event()
                self.land_requested = threading.Event()
                self.flight_task, self.land_task = identity, None
                self.flight_deadline = time.monotonic()+timeout
                self.flight_thread = threading.Thread(target=self.fly, args=(self.generation,), daemon=True)
                self.flight_thread.start()
            else:
                self.land_task = identity
                self.flight_deadline = min(self.flight_deadline, time.monotonic()+timeout)
                self.land_requested.set()
            return {"task_id": identity}

    def control(self):
        # Ground navigation stays on the physics owner. Air tasks run in a
        # separate UDP client; never send drone setpoints through World methods.
        scout = self.active.pop("scout", None)
        try:
            super().control()
        finally:
            if scout and self.tasks[scout]["state"] == "running":
                self.active["scout"] = scout

    def air_observation(self):
        with self.lock:
            snapshot = self.world.snapshot()
            scout = snapshot["robots"]["scout"]
            if not scout["armed"] or scout["position"][2] < .6:
                return None
            target_id = self.world.model.geom("red_target").id
            target = self.world.data.geom_xpos[target_id].copy()
            # A downward-facing ideal camera identifies the beacon only when
            # it is inside its cone and an actual MuJoCo ray reaches it.
            body_id = self.world.robots["scout"].body_id
            rotation = self.world.data.xmat[body_id].reshape(3, 3)
            axis = -rotation[:, 2]
            origin = np.asarray(scout["position"])+axis*.035
            ray = target-origin
            distance = np.linalg.norm(ray)
            if not .05 < distance <= 3.5 or np.dot(axis, ray/distance) < math.cos(math.radians(55)):
                return None
            hit = np.array([-1], dtype=np.int32)
            measured = mujoco.mj_ray(self.world.model, self.world.data, origin, ray/distance,
                                    np.ones(6, dtype=np.uint8), 1, body_id, hit)
            if hit[0] != target_id:
                return None
            return {"target": {"x": float(target[0]), "y": float(target[1])},
                "observation": {"epoch": snapshot["epoch"], "simulation_ns": round(snapshot["time"]*1e9),
                    "range_m": float(measured), "origin": origin.tolist(),
                    "sensor": "synthetic downward beacon camera cone and MuJoCo line-of-sight ray; not learned vision"}}

    def authority(self, generation):
        with self.lock:
            if self.generation != generation or self.flight_cancel.is_set():
                raise FlightCancelled("mission authority revoked")
            if time.monotonic() > self.flight_deadline:
                raise RuntimeError("air task time budget exceeded")
            if self.error:
                raise RuntimeError(f"physics fault: {self.error}")

    def finish_air(self, identity, state, **values):
        with self.lock:
            if identity and self.tasks[identity]["state"] == "running":
                self.tasks[identity].update(state=state, **values)
                if self.active.get("scout") == identity:
                    self.active.pop("scout")

    def fly(self, generation):
        client = FlightClient(self.world.mavlink.address[1], self.flight_cancel,
                              lambda: self.authority(generation))
        try:
            self.flight_phase = "taking off"
            client.takeoff()
            self.flight_phase = "surveying"
            found = None
            for point in SURVEY:
                found = client.goto(point, self.air_observation)
                if found:
                    break
            if found is None:
                raise RuntimeError("survey completed without a visible target")
            with self.lock:
                self.authority(generation)
                self.detection = found
                self.finish_air(self.flight_task, "succeeded", result=found)
                self.flight_phase = "sighting shared; awaiting return task"
            while not self.land_requested.is_set():
                client.pump()
            self.authority(generation)
            self.flight_phase = "returning to pad"
            # Return along the survey corridor, clear of the ground approach.
            client.goto([client.position()[0], -1., 1.4])
            client.goto(PAD)
            self.flight_phase = "landing"
            position = client.land()
            with self.lock:
                report = {"landed": True, "position": position.tolist(),
                    "simulation_ns": round(self.world.data.time*1e9), "epoch": self.world.epoch,
                    "transport": "MAVLink 2 UDP", "acknowledged": True, "commands": client.commands}
                self.landing_report = report
                self.finish_air(self.land_task, "succeeded", result=report)
                self.flight_phase = "landed"
        except Exception as error:
            self.flight_error = str(error)
            status = "cancelled" if isinstance(error, FlightCancelled) else "failed"
            self.finish_air(self.flight_task, status, error=str(error))
            self.finish_air(self.land_task, status, error=str(error))
            if client.armed_requested:
                self.flight_phase = "landing after stop" if status == "cancelled" else "landing after fault"
                try:
                    position = client.land()
                    with self.lock:
                        self.landing_report = {"landed": True, "position": position.tolist(),
                            "simulation_ns": round(self.world.data.time*1e9), "epoch": self.world.epoch,
                            "transport": "MAVLink 2 UDP", "acknowledged": True, "cleanup": True}
                    self.flight_phase = "landed"
                except Exception as cleanup_error:
                    self.flight_error += f"; landing confirmation failed: {cleanup_error}"
                    self.flight_phase = "lease landing; check telemetry"
            else:
                self.flight_phase = "parked"
        finally:
            client.close()

    def snapshot(self):
        with self.lock:
            result = super().snapshot()
            result.update(mission_mode="air_ground", flight_phase=self.flight_phase,
                detection=copy.deepcopy(self.detection), landing=copy.deepcopy(self.landing_report),
                flight_error=self.flight_error, flight_busy=self.flight_busy(),
                transport="local A2A task handoff; real MAVLink 2 UDP for drone control",
                localization="shared simulator ENU frame; simulated motion capture")
            return result


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument('--sensor-mode', action='store_true')
    parser.add_argument('--seed', type=int, default=10000)
    parser.add_argument('--record-dir')
    parser.add_argument('--port', type=int, default=int(os.environ.get('AIR_GROUND_SIM_PORT', '8915')))
    parser.add_argument('--mavlink-port', type=int, default=int(os.environ.get('AIR_GROUND_MAVLINK_PORT', '14670')))
    parser.add_argument('--scenario', choices=['normal', 'absent', 'occluded', 'obstructed'], default='normal')
    args = parser.parse_args()
    handler = Handler
    if args.sensor_mode:
        from .physics import random_scene
        from .sensor_runtime import SensorRuntime, SensorHandler
        config = random_scene(args.seed)
        if args.scenario == 'absent':
            config['target_present'] = False
        elif args.scenario == 'occluded':
            config['occluders'].append({'name':'target_cover','position':[config['target_position'][0],config['target_position'][1],.35],
                'half_size':[.35,.35,.35], 'rgba':[.3,.3,.3,1.]})
        elif args.scenario == 'obstructed':
            config['sensor_noise']['lidar_dropout'] = 1.
        world = World(mavlink_bind=('127.0.0.1',args.mavlink_port),scene_config=config,sensor_mode=True)
        runtime = SensorRuntime(world,args.record_dir)
        handler = SensorHandler
    else:
        runtime = AirGroundRuntime(World(mavlink_bind=('127.0.0.1',args.mavlink_port)))
    server = ThreadingHTTPServer(('127.0.0.1',args.port), handler)
    server.runtime = runtime
    server.static_root = Path(__file__).resolve().parent/"static"
    runtime.thread = threading.Thread(target=runtime.run, daemon=True)
    runtime.thread.start()
    if args.sensor_mode:
        runtime.start_sensors()
    def stop(*_):
        runtime.stop()
        threading.Thread(target=server.shutdown, daemon=True).start()
    signal.signal(signal.SIGTERM, stop)
    signal.signal(signal.SIGINT, stop)
    print(f"Air-ground courtyard at http://127.0.0.1:{server.server_port}; waiting for Start", flush=True)
    try:
        server.serve_forever()
    finally:
        runtime.stop()
        if runtime.flight_thread:
            runtime.flight_thread.join(16)
        runtime.quit.set()
        runtime.thread.join(2)
        if args.sensor_mode and runtime.sensor_thread:
            runtime.sensor_thread.join(35)
            if runtime.sensor_thread.is_alive():
                raise RuntimeError('sensor worker did not finish; durable outbox retained')
            if runtime.recorder:
                with runtime.lock:
                    final_tasks = {'generation':runtime.generation,'tasks':copy.deepcopy(list(runtime.tasks.values())[-20:]),
                        'flight_phase':runtime.flight_phase,'flight_error':runtime.flight_error,'shutdown':True}
                    final_stamp = {'epoch':runtime.world.epoch,'simulation_ns':round(runtime.world.data.time*1e9)}
                runtime.record('task',final_tasks,final_stamp)
                print(json.dumps(runtime.recorder.close()), flush=True)
        runtime.world.close()
        server.server_close()


if __name__ == "__main__":
    main()
