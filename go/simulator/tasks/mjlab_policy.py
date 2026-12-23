"""Pinned Unitree MJLab G1 locomotion policy for explicit simulation episodes.

The upstream deploy.yaml owns the observation/action ABI and actuator gains.
Only joint targets are returned; the existing simulator applies bounded motor
torques. This adapter does not move the floating base or alter observations.
"""

import hashlib
import math
import time
from collections import deque
from pathlib import Path

import numpy as np
import onnxruntime as ort
import yaml

from g1_sim.simulation import JOINT_NAMES


PROFILE = "unitree-mjlab-29dof"
SOURCE_COMMIT = "867434c6092953e26945fb099616b15be455941a"
MODEL_SHA256 = "2a66ca6336eadb3c0b34b557763f3e06d01ff8fcf6260dd4cedbd69d6093fc28"
CONFIG_SHA256 = "76388fe66f4d10bb445aa782cf58dfd83f6f6c845ba30cf82a1e84c101ecc224"
TERMS = (
    "base_ang_vel", "projected_gravity", "velocity_commands", "gait_phase",
    "joint_pos_rel", "joint_vel_rel", "last_action",
)


class MJLabPolicy:
    def __init__(self, directory=Path("mjlab-policy")):
        directory = Path(directory)
        for name, digest in (("policy.onnx", MODEL_SHA256), ("deploy.yaml", CONFIG_SHA256)):
            if hashlib.sha256((directory / name).read_bytes()).hexdigest() != digest:
                raise ValueError(f"Pinned MJLab policy asset mismatch: {name}")
        config = yaml.safe_load((directory / "deploy.yaml").read_text())
        if config["joint_ids_map"] != list(range(29)):
            raise ValueError("MJLab policy requires the G1 motor joint order")
        observations = config["observations"]
        if tuple(observations) != TERMS or any(
            term["history_length"] != 1 or term["clip"] is not None
            or any(scale != 1 for scale in term["scale"])
            for term in observations.values()
        ):
            raise ValueError("Unsupported MJLab observation ABI")
        self.period = float(config["step_dt"])
        self.gait_period = float(observations["gait_phase"]["params"]["period"])
        if self.period != .02 or self.gait_period != .6:
            raise ValueError("Unsupported MJLab controller period")
        self.default = np.asarray(config["default_joint_pos"], dtype=np.float64)
        self.kp = np.asarray(config["stiffness"], dtype=np.float64)
        self.kd = np.asarray(config["damping"], dtype=np.float64)
        action = config["actions"]["JointPositionAction"]
        self.scale = np.asarray(action["scale"], dtype=np.float64)
        if action["clip"] is not None or not np.array_equal(action["offset"], self.default):
            raise ValueError("Unsupported MJLab action ABI")
        options = ort.SessionOptions()
        options.intra_op_num_threads = 1
        self.net = ort.InferenceSession(
            str(directory / "policy.onnx"), options, providers=["CPUExecutionProvider"]
        )
        if ([(x.name, x.shape) for x in self.net.get_inputs()] != [("obs", [1, 98])]
                or [(x.name, x.shape) for x in self.net.get_outputs()] != [("actions", [1, 29])]
                or self.net.get_modelmeta().custom_metadata_map["joint_names"].split(",") != JOINT_NAMES):
            raise ValueError("MJLab model does not match the pinned G1 ABI")
        self.inference_ms = deque(maxlen=30000)
        self.reset()

    def reset(self):
        self.action = np.zeros(29, dtype=np.float32)
        self.phase = 0.0
        self.updates = 0
        self.inference_ms.clear()

    def observation(self, angular_velocity, gravity, command, q, dq):
        # Match upstream observations.h: advance phase even while stationary,
        # but supply zero phase terms when the command norm is below 0.1.
        self.phase = (self.phase + self.period / self.gait_period) % 1.0
        phase = self.phase * math.tau
        gait = [math.sin(phase), math.cos(phase)] if np.linalg.norm(command) >= .1 else [0., 0.]
        obs = np.r_[angular_velocity, gravity, command, gait,
                    np.asarray(q) - self.default, dq, self.action].astype(np.float32)
        if obs.shape != (98,) or not np.isfinite(obs).all():
            raise ValueError("MJLab observations require 98 finite values")
        return obs[None, :]

    def targets(self, angular_velocity, gravity, command, q, dq):
        obs = self.observation(angular_velocity, gravity, command, q, dq)
        started = time.perf_counter()
        action = self.net.run(["actions"], {"obs": obs})[0]
        self.inference_ms.append((time.perf_counter() - started) * 1000)
        if action.shape != (1, 29) or not np.isfinite(action).all():
            raise RuntimeError("MJLab policy returned invalid joint actions")
        self.action = action[0].copy()
        self.updates += 1
        return self.default + self.scale * self.action

    def provenance(self):
        return {
            "profile": PROFILE,
            "repository": "https://github.com/unitreerobotics/unitree_rl_mjlab",
            "commit": SOURCE_COMMIT,
            "model_sha256": MODEL_SHA256,
            "config_sha256": CONFIG_SHA256,
        }
