"""House dynamics and bounded skills. The LLM never writes actuator commands."""
from __future__ import annotations

from collections import deque
import copy
import heapq
import math
import threading
import time
import uuid

import mujoco

from .scene import LANDMARKS, OBSTACLES, ROOMS, STARTS, xml


def finite(value, low, high):
    return type(value) in (float, int) and math.isfinite(value) and low <= value <= high


class World:
    def __init__(self):
        self.lock = threading.RLock()
        self.model = mujoco.MjModel.from_xml_string(xml())
        self.data = mujoco.MjData(self.model)
        self.events = deque(maxlen=400)
        self.tasks = {}
        self.epoch = 0
        self.sequence = 0
        self.reset()

    def event(self, kind, message, **fields):
        self.sequence += 1
        self.events.append(dict(sequence=self.sequence, kind=kind, message=message,
                                at=time.time(), simulation_seconds=round(self.data.time, 3), **fields))

    def position(self, name):
        return [float(self.data.qpos[self.model.joint(name + "_" + axis).qposadr[0]]) for axis in ("x", "y")]

    def reset(self):
        with self.lock:
            self.stop()
            self.epoch += 1
            self.run_id = uuid.uuid4().hex
            mujoco.mj_resetData(self.model, self.data)
            self.targets = copy.deepcopy(STARTS)
            for name, pos in STARTS.items():
                for axis, value in zip(("x", "y"), pos):
                    self.data.qpos[self.model.joint(name + "_" + axis).qposadr[0]] = value
                    self.data.ctrl[self.model.actuator(name + "_" + axis).id] = value
            mujoco.mj_forward(self.model, self.data)
            self.appliances = {"air_conditioner": {"on": False, "target_c": 22., "room": "living_room"},
                               "living_room_light": {"on": False, "brightness": .65},
                               "dishwasher": {"on": False, "remaining_seconds": 0.}}
            self.temperature = 27.
            self.solar_watts = 2400.
            self.dirt = {room: 1. for room in ROOMS}
            self.cup = {"location": "kitchen_pickup", "held_by": None}
            self.enabled = False
            self.captured_at = time.time()
            self.event("reset", "House reset. Waiting for a request.")
            return self.snapshot()

    def stop(self):
        with self.lock:
            self.generation = uuid.uuid4().hex
            self.enabled = False
            for task in self.tasks.values():
                if task["state"] == "running":
                    task.update(state="canceled", error="Stopped by operator")
            self.targets = {name: self.position(name) for name in STARTS}
            self.data.qvel[:] = 0
            for name, pos in self.targets.items():
                for axis, value in zip(("x", "y"), pos):
                    self.data.ctrl[self.model.actuator(name + "_" + axis).id] = value
            self.event("stop", "Robot commands revoked.")
            return {"generation": self.generation, "stopped": True}

    def start(self):
        with self.lock:
            self.enabled = True
            return {"generation": self.generation, "epoch": self.epoch}

    def snapshot(self):
        with self.lock:
            return copy.deepcopy({"domain": "simulation", "run_id": self.run_id, "epoch": self.epoch,
                "simulation_seconds": round(self.data.time, 3), "generation": self.generation,
                "captured_at": self.captured_at,
                "enabled": self.enabled, "rooms": ROOMS, "landmarks": LANDMARKS,
                "obstacles": OBSTACLES, "appliances": self.appliances,
                "sensors": {"living_room_temperature_c": round(self.temperature, 2),
                            "solar_watts": round(self.solar_watts), "house_load_watts": self.load()},
                "robots": [{"id": name, "position": self.position(name),
                            "capabilities": ["navigate", "pick", "place"] if name == "helper" else ["navigate", "clean"],
                            "embodiment": "simulated"} for name in STARTS],
                "cup": self.cup, "dirt": self.dirt,
                "tasks": list(self.tasks.values())[-30:], "events": list(self.events)[-100:],
                "measurement_note": "Simulated encoders and appliance sensors; known floor plan. Grasp and cleaning are task-level models, not contact-policy validation."})

    def load(self):
        return 250 + 900 * self.appliances["air_conditioner"]["on"] + 700 * self.appliances["dishwasher"]["on"] + 12 * self.appliances["living_room_light"]["on"]

    def appliance(self, name, values, generation, actor="agent"):
        with self.lock:
            self.admit(generation)
            if name not in self.appliances or not isinstance(values, dict) or not values:
                raise ValueError("choose an existing appliance and settings")
            allowed = {"air_conditioner": {"on", "target_c"}, "living_room_light": {"on", "brightness"}, "dishwasher": {"on"}}[name]
            if set(values) - allowed or any(k == "on" and type(v) is not bool for k, v in values.items()):
                raise ValueError("unsupported appliance setting")
            if "target_c" in values and not finite(values["target_c"], 18, 30):
                raise ValueError("target_c must be 18..30")
            if "brightness" in values and not finite(values["brightness"], 0, 1):
                raise ValueError("brightness must be 0..1")
            self.appliances[name].update(values)
            if name == "dishwasher" and values.get("on"):
                self.appliances[name]["remaining_seconds"] = 120.
            self.event("appliance", f"{name} settings changed", appliance=name, values=values, actor=actor)
            return copy.deepcopy(self.appliances[name])

    def admit(self, generation):
        if not self.enabled or generation != self.generation:
            raise ValueError("request revoked; start a new task after Stop or reset")

    def blocked(self, pos, robot):
        x, y = pos
        radius = .36 if robot == "helper" else .30
        if not (-5.6 <= x <= 5.6 and -3.6 <= y <= 3.6):
            return True
        if any(abs(x - ox) < sx + radius and abs(y - oy) < sy + radius for _, ox, oy, sx, sy in OBSTACLES):
            return True
        return any(math.dist(pos, self.position(peer)) < .72 for peer in STARTS if peer != robot)

    def route(self, robot, target):
        # 20 cm A* grid over the admitted blueprint, with live peer exclusion.
        scale = .2
        start = tuple(round(v / scale) for v in self.position(robot))
        goal = tuple(round(v / scale) for v in target)
        def point(cell):
            return [v * scale for v in cell]
        if self.blocked(point(goal), robot):
            raise ValueError("destination is blocked")
        frontier, costs, previous = [(0., start)], {start: 0.}, {}
        while frontier:
            _, cell = heapq.heappop(frontier)
            if cell == goal:
                path = []
                while cell != start:
                    path.append(point(cell))
                    cell = previous[cell]
                return list(reversed(path)) or [point(goal)]
            for dx, dy in ((1, 0), (-1, 0), (0, 1), (0, -1)):
                nxt = (cell[0] + dx, cell[1] + dy)
                cost = costs[cell] + 1
                if cost < costs.get(nxt, math.inf) and not self.blocked(point(nxt), robot):
                    costs[nxt], previous[nxt] = cost, cell
                    heapq.heappush(frontier, (cost + abs(nxt[0] - goal[0]) + abs(nxt[1] - goal[1]), nxt))
        raise ValueError("no clear route to destination")

    def submit(self, robot, action, target, request_id, generation):
        with self.lock:
            self.admit(generation)
            if robot not in STARTS or not isinstance(request_id, str) or not 1 <= len(request_id) <= 128:
                raise ValueError("invalid robot or request identity")
            command = dict(robot=robot, action=action, target=target, generation=generation)
            if request_id in self.tasks:
                task = self.tasks[request_id]
                if task["command"] != command:
                    raise ValueError("request identity reused with different command")
                return copy.deepcopy(task)
            if len(self.tasks) >= 500:
                completed = next((key for key, value in self.tasks.items() if value["state"] != "running"), None)
                if completed is None:
                    raise ValueError("task store full")
                del self.tasks[completed]
            if any(t["state"] == "running" and t["robot"] == robot for t in self.tasks.values()):
                raise ValueError("robot already has an active task")
            capabilities = {"helper": {"navigate", "pick", "place"}, "vacuum": {"navigate", "clean"}}
            if action not in capabilities[robot]:
                raise ValueError(f"{robot} does not have the {action} capability")
            path = []
            if action == "navigate":
                if target not in LANDMARKS:
                    raise ValueError("unknown destination")
                path = self.route(robot, LANDMARKS[target])
            elif action == "clean":
                if target not in ROOMS:
                    raise ValueError("unknown room")
                path = self.route(robot, ROOMS[target]["target"])
            elif action == "pick":
                if target != "cup" or self.cup["held_by"] or self.cup["location"] not in LANDMARKS:
                    raise ValueError("cup unavailable")
                if math.dist(self.position(robot), LANDMARKS[self.cup["location"]]) > .35:
                    raise ValueError("navigate to the cup before picking it up")
            elif action == "place":
                if self.cup["held_by"] != robot or target not in {"kitchen_pickup", "living_room_dropoff"}:
                    raise ValueError("hold the cup and choose a dropoff location")
                if math.dist(self.position(robot), LANDMARKS[target]) > .35:
                    raise ValueError("navigate to the dropoff before placing")
            task = dict(id=request_id, command=command, robot=robot, action=action, target=target,
                        state="running", path=path, elapsed=0., progress=0., started_at=time.time())
            self.tasks[request_id] = task
            self.event("skill_start", f"{robot}: {action} {target}", task_id=request_id)
            return copy.deepcopy(task)

    def step(self, dt=.02):
        with self.lock:
            for task in self.tasks.values():
                if task["state"] != "running":
                    continue
                task["elapsed"] += dt
                robot = task["robot"]
                pos = self.position(robot)
                if task["elapsed"] > 90:
                    task.update(state="failed", error="skill deadline exceeded")
                    self.targets[robot] = pos
                    continue
                if task["path"]:
                    point = task["path"][0]
                    if self.blocked(point, robot):
                        task.update(state="failed", error="route blocked by a peer or obstacle")
                        self.targets[robot] = pos
                        continue
                    distance = math.dist(pos, point)
                    if distance < .09:
                        task["path"].pop(0)
                    else:
                        self.targets[robot] = [v + (t - v) * min(1., .20 / distance) for v, t in zip(pos, point)]
                    continue
                self.targets[robot] = pos
                if task["action"] == "clean":
                    room = task["target"]
                    self.dirt[room] = max(0., self.dirt[room] - dt / 4)
                    task["progress"] = round(1 - self.dirt[room], 3)
                    if self.dirt[room] > 0:
                        continue
                elif task["action"] == "pick":
                    self.cup.update(held_by=robot, location=robot)
                elif task["action"] == "place":
                    self.cup.update(held_by=None, location=task["target"])
                task.update(state="completed", progress=1., result={"position": pos, "cup": dict(self.cup), "dirt": dict(self.dirt)})
                self.event("skill_complete", f"{robot}: {task['action']} completed", task_id=task["id"])
            for name, target in self.targets.items():
                for axis, value in zip(("x", "y"), target):
                    self.data.ctrl[self.model.actuator(name + "_" + axis).id] = value
            for _ in range(round(dt / self.model.opt.timestep)):
                mujoco.mj_step(self.model, self.data)
            ac = self.appliances["air_conditioner"]
            equilibrium = ac["target_c"] if ac["on"] else 27.
            self.temperature += (equilibrium - self.temperature) * dt / 12
            dishwasher = self.appliances["dishwasher"]
            if dishwasher["on"]:
                dishwasher["remaining_seconds"] = max(0., dishwasher["remaining_seconds"] - dt)
                if not dishwasher["remaining_seconds"]:
                    dishwasher["on"] = False
            self.captured_at = time.time()
