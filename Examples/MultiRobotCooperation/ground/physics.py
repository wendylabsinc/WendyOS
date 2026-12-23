"""Two independently controlled Go2 robots in one MuJoCo collision world.

This module opens no robot, DDS or network connection. Its only locomotion is
joint torque followed by mj_step. The caller serializes access and refreshes
body-frame velocity commands at least every 200 ms. Only reset sets root poses.
"""

from __future__ import annotations

import copy
from dataclasses import dataclass
import hashlib
import json
import math
from pathlib import Path
import sys
import time
import xml.etree.ElementTree as ET

import mujoco
import numpy as np
import yaml


REPOSITORY = Path(__file__).resolve().parents[3]
GO2_SOURCE = REPOSITORY / "go/simulator/go2"
if str(GO2_SOURCE) not in sys.path:
    sys.path.insert(0, str(GO2_SOURCE))

from go2_sim.policy import WalkingPolicy
from go2_sim.scene import export_scene, compact_json, numbers, xyzw


DEFAULT_ASSETS = GO2_SOURCE / "assets"
TIMESTEP = 0.002
COMMAND_TIMEOUT = 0.2
VELOCITY_LIMITS = np.array([0.8, 0.5, 1.0])
STARTS = {"scout": (-2.0, -1.0, 0.0), "inspector": (-2.0, 1.0, 0.0)}
BOUNDS = {"x": [-4.0, 4.0], "y": [-3.0, 3.0]}
TARGET = {"name": "red_target", "position": [2.0, 1.0, 0.25],
          "half_size": [0.15, 0.15, 0.25]}


def _verify_assets(assets: Path):
    """Use exactly the existing simulator's pinned model/controller bundle."""
    lock = GO2_SOURCE / "assets.lock.json"
    manifest = json.loads(lock.read_text())
    for entry in manifest["files"]:
        path = assets / entry["path"]
        if (not path.is_file() or path.stat().st_size != entry["size"]
                or hashlib.sha256(path.read_bytes()).hexdigest() != entry["sha256"]):
            raise ValueError(f"missing or invalid pinned Go2 asset {path}; run "
                             f"python3 {GO2_SOURCE / 'tools/fetch_assets.py'}")
    return {"bundle": manifest["bundle"],
            "lock_sha256": hashlib.sha256(lock.read_bytes()).hexdigest()}


def _model_xml(assets: Path, *, starts=None, walls=True):
    starts = STARTS if starts is None else starts
    source = ET.parse(assets / "robot/go2.xml").getroot()
    root = ET.Element("mujoco", model="two_go2_shared_world")
    ET.SubElement(root, "compiler", angle="radian",
                  meshdir=str((assets / "robot/assets").resolve()))
    ET.SubElement(root, "option", timestep=str(TIMESTEP))
    root.append(copy.deepcopy(source.find("default")))
    root.append(copy.deepcopy(source.find("asset")))
    visual = ET.SubElement(root, "visual")
    ET.SubElement(visual, "headlight", diffuse=".7 .7 .7", ambient=".25 .25 .25")
    world = ET.SubElement(root, "worldbody")
    ET.SubElement(world, "light", pos="0 0 5", directional="true")
    ET.SubElement(world, "geom", name="floor", type="plane", size="5 4 .05",
                  rgba=".13 .18 .23 1")
    for name, pos, size in ((
            ("west", "-4.1 0 .25", ".1 3.1 .25"),
            ("east", "4.1 0 .25", ".1 3.1 .25"),
            ("south", "0 -3.1 .25", "4.1 .1 .25"),
            ("north", "0 3.1 .25", "4.1 .1 .25")) if walls else ()):
        ET.SubElement(world, "geom", name=f"wall_{name}", type="box", pos=pos,
                      size=size, rgba=".28 .33 .38 1")
    ET.SubElement(world, "geom", name=TARGET["name"], type="box",
                  pos="2 1 .25", size=".15 .15 .25", rgba=".85 .08 .06 1")
    actuators = ET.SubElement(root, "actuator")
    for robot_id, color in (("scout", ".12 .65 1 1"), ("inspector", "1 .65 .12 1")):
        if robot_id not in starts:
            continue
        body = copy.deepcopy(source.find("worldbody/body"))
        for element in body.iter():
            if "name" in element.attrib:
                element.set("name", f"{robot_id}/{element.get('name')}")
            if element.tag == "geom" and element.get("class") != "visual":
                # The shared exporter hides group-3 collision proxies. Both
                # robots still use the original contact geometry and masks.
                element.set("group", "3")
        ET.SubElement(body, "geom", name=f"{robot_id}/identity", type="box",
                      size=".075 .035 .012", pos="0 0 .075", group="2",
                      contype="0", conaffinity="0", mass="0", rgba=color)
        world.append(body)
        for original in source.find("actuator"):
            actuator = copy.deepcopy(original)
            actuator.set("name", f"{robot_id}/{original.get('name')}")
            actuator.set("joint", f"{robot_id}/{original.get('joint')}")
            actuators.append(actuator)
    return root


def _model(assets: Path):
    return mujoco.MjModel.from_xml_string(ET.tostring(_model_xml(assets), encoding="unicode"))


@dataclass
class _Robot:
    policy: WalkingPolicy
    body_id: int
    root_q: int
    root_v: int
    qaddr: np.ndarray
    vaddr: np.ndarray
    actuators: np.ndarray
    torque_ranges: np.ndarray
    command: np.ndarray
    applied: np.ndarray
    target: np.ndarray
    mode: str = "standing"
    received_clock: float | None = None
    received_sim: float | None = None


class World:
    """Single-owner physics object; external task/transport code owns its lock."""

    def __init__(self, asset_dir=None, *, monotonic=time.monotonic, model=None, starts=None):
        self.assets = Path(asset_dir) if asset_dir is not None else DEFAULT_ASSETS
        self.provenance = _verify_assets(self.assets)
        self.starts = copy.deepcopy(STARTS if starts is None else starts)
        self.model = _model(self.assets) if model is None else model
        self.data = mujoco.MjData(self.model)
        self._view_data = mujoco.MjData(self.model)
        self._clock = monotonic
        with (self.assets / "policy/mujoco.yaml").open() as stream:
            self.joint_names = yaml.safe_load(stream)["model_joint_names"]
        self.robots = {}
        for robot_id in self.starts:
            policy = WalkingPolicy(self.assets)
            joints = [self.model.joint(f"{robot_id}/{name}").id for name in self.joint_names]
            if not self.model.jnt_actfrclimited[joints].all():
                raise ValueError("Go2 joints must retain actuator force limits")
            actuator_joints = {int(self.model.actuator_trnid[index, 0]): index
                               for index in range(self.model.nu)
                               if self.model.actuator_trntype[index] == mujoco.mjtTrn.mjTRN_JOINT}
            root = self.model.joint(f"{robot_id}/root").id
            self.robots[robot_id] = _Robot(
                policy, self.model.body(f"{robot_id}/base").id,
                int(self.model.jnt_qposadr[root]), int(self.model.jnt_dofadr[root]),
                self.model.jnt_qposadr[joints].copy(), self.model.jnt_dofadr[joints].copy(),
                np.array([actuator_joints[joint] for joint in joints]),
                self.model.jnt_actfrcrange[joints].copy(), np.zeros(3), np.zeros(3),
                policy.default.copy())
        periods = {robot.policy.period for robot in self.robots.values()}
        if len(periods) != 1:
            raise ValueError("all walking policies must have the same period")
        period = periods.pop()
        self.decimation = round(period / TIMESTEP)
        if self.decimation < 1 or not math.isclose(self.decimation * TIMESTEP, period):
            raise ValueError("policy period must be an integer number of physics steps")
        self._scene = None
        self.epoch = 0
        self.reset()

    def reset(self):
        self.epoch += 1
        self.mode = "running"
        self._steps = 0
        self._last_clock = self._clock()
        mujoco.mj_resetData(self.model, self.data)
        for robot_id, robot in self.robots.items():
            x, y, yaw = self.starts[robot_id]
            q = robot.root_q
            self.data.qpos[q:q + 7] = [x, y, .34, math.cos(yaw / 2), 0, 0, math.sin(yaw / 2)]
            self.data.qpos[robot.qaddr] = robot.policy.default
            robot.policy.reset()
            robot.command[:] = robot.applied[:] = 0
            robot.target = robot.policy.default.copy()
            robot.received_clock = robot.received_sim = None
            robot.mode = "standing"
        mujoco.mj_forward(self.model, self.data)

    def command(self, robot_id, vx, vy, wz):
        robot = self.robots[robot_id]
        if robot.mode not in {"standing", "moving"} or self.mode == "fault":
            raise ValueError(f"cannot command {robot_id} while {robot.mode}")
        values = (vx, vy, wz)
        if any(isinstance(v, (bool, np.bool_)) or not isinstance(v, (int, float, np.integer, np.floating)) for v in values):
            raise ValueError("velocity must contain three finite numbers")
        # Check bounds before float conversion, including arbitrarily large
        # integers received from a JSON client.
        if any(abs(v) > limit for v, limit in zip(values, VELOCITY_LIMITS)):
            raise ValueError(f"velocity exceeds limits {VELOCITY_LIMITS.tolist()}")
        command = np.asarray(values, dtype=np.float64)
        if not np.isfinite(command).all() or np.any(np.abs(command) > VELOCITY_LIMITS):
            raise ValueError(f"velocity exceeds limits {VELOCITY_LIMITS.tolist()}")
        robot.command[:] = command
        robot.received_clock = self._clock()
        robot.received_sim = float(self.data.time)

    def stop(self, robot_id=None):
        """Clear velocity requests; the walking controller physically settles."""
        robots = self.robots.values() if robot_id is None else [self.robots[robot_id]]
        for robot in robots:
            robot.command[:] = 0
            robot.received_clock = robot.received_sim = None

    def prepare_step(self):
        """Apply this controller's torques; an enclosing shared world may integrate."""
        if not np.isfinite(self.data.qpos).all() or not np.isfinite(self.data.qvel).all():
            self.stop()
            self.mode = "fault"
            raise RuntimeError("non-finite MuJoCo state")
        now = self._clock()
        for robot_id, robot in self.robots.items():
            if (now < self._last_clock or robot.received_clock is None
                    or now - robot.received_clock >= COMMAND_TIMEOUT
                    or self.data.time - robot.received_sim >= COMMAND_TIMEOUT):
                robot.command[:] = 0
            rotation = self.data.xmat[robot.body_id].reshape(3, 3)
            if self.data.time > .5 and (self.data.qpos[robot.root_q + 2] < .13 or rotation[2, 2] < .35):
                robot.mode = "fallen"
                self.stop(robot_id)
                robot.applied[:] = 0
            delta = np.array([1.0, 1.0, 2.0]) * TIMESTEP
            robot.applied += np.clip(robot.command - robot.applied, -delta, delta)
            q, dq = self.data.qpos[robot.qaddr], self.data.qvel[robot.vaddr]
            if robot.mode == "fallen":
                torque = -2.0 * dq
            else:
                if self._steps % self.decimation == 0:
                    gravity = rotation.T @ np.array([0.0, 0.0, -1.0])
                    robot.target = robot.policy.targets(
                        self.data.qvel[robot.root_v + 3:robot.root_v + 6], gravity,
                        robot.applied, q, dq)
                torque = robot.policy.kp * (robot.target - q) - robot.policy.kd * dq
                robot.mode = "moving" if np.linalg.norm(robot.applied) > .01 else "standing"
            torque = np.clip(torque, robot.torque_ranges[:, 0], robot.torque_ranges[:, 1])
            limited = self.model.actuator_ctrllimited[robot.actuators].astype(bool)
            ranges = self.model.actuator_ctrlrange[robot.actuators]
            torque[limited] = np.clip(torque[limited], ranges[limited, 0], ranges[limited, 1])
            self.data.ctrl[robot.actuators] = torque
        self._last_clock = now

    def step(self):
        self.prepare_step()
        mujoco.mj_step(self.model, self.data)
        self._steps += 1

    def scene(self):
        if self._scene is None:
            result = export_scene(self.model)
            result["robot_bodies"] = {key: robot.body_id for key, robot in self.robots.items()}
            result["robot_body"] = next(iter(self.robots.values())).body_id
            result["bounds"] = copy.deepcopy(BOUNDS)
            result["target"] = copy.deepcopy(TARGET)
            result.pop("id", None)
            result["id"] = hashlib.sha256(compact_json(result)).hexdigest()
            self._scene = result
        return copy.deepcopy(self._scene)

    def snapshot(self):
        # mj_step leaves derived body transforms at the beginning of its step.
        # Compute browser poses for the exact current integration positions in
        # a private buffer, without touching physics acceleration/contact state.
        self._view_data.qpos[:] = self.data.qpos
        mujoco.mj_kinematics(self.model, self._view_data)
        robots = {}
        for robot_id, robot in self.robots.items():
            q, v = robot.root_q, robot.root_v
            quaternion = self.data.qpos[q + 3:q + 7]
            w, x, y, z = quaternion
            robots[robot_id] = {
                "position": self.data.qpos[q:q + 3].tolist(),
                "quaternion_wxyz": quaternion.tolist(),
                "yaw": math.atan2(2 * (w * z + x * y), 1 - 2 * (y * y + z * z)),
                "linear_velocity_world": self.data.qvel[v:v + 3].tolist(),
                "angular_velocity_body": self.data.qvel[v + 3:v + 6].tolist(),
                "command": robot.command.tolist(), "applied_command": robot.applied.tolist(),
                "mode": robot.mode, "body_id": robot.body_id,
                "joint_q": self.data.qpos[robot.qaddr].tolist(),
                "joint_torque": self.data.qfrc_actuator[robot.vaddr].tolist(),
            }
        return {"time": float(self.data.time), "epoch": self.epoch, "mode": self.mode,
                "ncontact": int(self.data.ncon), "robots": robots,
                "body_positions": numbers(self._view_data.xpos),
                "body_quaternions_xyzw": xyzw(self._view_data.xquat)}
