"""Two Go2s, static surveyed geometry and noisy independently timestamped LiDAR.

This sensor backend may read MuJoCo poses to synthesize measurements. Neither
the estimator nor the rendezvous controller receives those simulator poses.
Locomotion is the existing pinned Go2 policy, joint torque and mj_step.
"""
from __future__ import annotations

import copy
import hashlib
import math
from pathlib import Path
import time
import xml.etree.ElementTree as ET

import mujoco
import numpy as np

from ground import physics as ground


LANDMARKS = [
    {"name": "north_bench", "position": [-1.4, 2.65, .65], "half_size": [1.05, .13, .65], "yaw": .08},
    {"name": "west_pillar", "position": [-3.45, -.7, .65], "half_size": [.21, .53, .65], "yaw": -.13},
    {"name": "east_cabinet", "position": [3.4, -1.65, .7], "half_size": [.30, .65, .7], "yaw": .25},
    {"name": "north_east_pillar", "position": [2.4, 2.6, .65], "half_size": [.43, .22, .65], "yaw": -.25},
    {"name": "south_bench", "position": [-.3, -2.6, .6], "half_size": [.72, .16, .6], "yaw": .18},
]
CAPABILITIES = ["ground.mobility", "peer.rendezvous"]


class World(ground.World):
    def __init__(self, asset_dir=None, *, seed=43, starts=None, monotonic=time.monotonic):
        # These are physical test initial conditions, never navigation goals or
        # localization priors. Callers may vary them without changing tasks.
        starts = starts or {"scout": (-2., -1.1, .2), "inspector": (1.7, 1.1, -2.2)}
        self.seed = int(seed)
        self.landmarks = copy.deepcopy(LANDMARKS)
        assets = Path(asset_dir or ground.DEFAULT_ASSETS)
        root = ground._model_xml(assets, starts=starts, walls=False)
        root.set("model", "ground_peer_awareness")
        body = root.find("worldbody")
        body.remove(body.find("geom[@name='red_target']"))
        for box in self.landmarks:
            ET.SubElement(body, "geom", name=box['name'], type="box",
                          pos=' '.join(map(str, box['position'])),
                          size=' '.join(map(str, box['half_size'])),
                          euler=f"0 0 {box['yaw']}", rgba=".30 .37 .44 1")
        model = mujoco.MjModel.from_xml_string(ET.tostring(root, encoding="unicode"))
        super().__init__(assets, monotonic=monotonic, model=model, starts=starts)

    def reset(self):
        super().reset()
        self._rngs = {name: np.random.default_rng(np.random.SeedSequence([self.seed, self.epoch, i]))
                      for i, name in enumerate(self.robots)}
        self._packets = {}

    def blueprint(self):
        value = {'schema': 'wendy.courtyard.blueprint.v1', 'frame': 'courtyard ENU floor origin',
                 'bounds': {'x': [-3.1, 3.1], 'y': [-2.25, 2.25]},
                 'objects': copy.deepcopy(self.landmarks)}
        value['id'] = hashlib.sha256(ground.compact_json(value)).hexdigest()
        return value

    def scene(self):
        result = super().scene()
        result.pop('target', None)
        result.pop('id', None)
        result['id'] = hashlib.sha256(ground.compact_json(result)).hexdigest()
        return result

    def lidar_capture(self, robot_id):
        robot = self.robots[robot_id]
        stamp = round(self.data.time*1e9)
        cached = self._packets.get(robot_id)
        if cached and cached['simulation_ns'] == stamp:
            return copy.deepcopy(cached)
        q = robot.root_q
        position = self.data.qpos[q:q+3].copy()
        w, x, y, z = self.data.qpos[q+3:q+7]
        yaw = math.atan2(2*(w*z+x*y), 1-2*(y*y+z*z))
        roll = math.atan2(2*(w*x+y*z), 1-2*(x*x+y*y))
        pitch = math.asin(float(np.clip(2*(w*y-z*x), -1., 1.)))
        angles = np.linspace(-np.pi, np.pi, 360, endpoint=False)
        offset = np.array([.20, 0., .10])
        origin = position+[math.cos(yaw)*offset[0], math.sin(yaw)*offset[0], offset[2]]
        rng = self._rngs[robot_id]
        ranges, status = [], []
        geom_id = np.zeros(1, dtype=np.int32)
        for angle in angles+yaw:
            direction = np.array([math.cos(angle), math.sin(angle), 0.])
            hit = mujoco.mj_ray(self.model, self.data, origin, direction, None, 1, robot.body_id, geom_id)
            measured = hit+.006+rng.normal(0., .012)
            if rng.random() < .02:
                ranges.append(None); status.append('dropout')
            elif hit < 0. or hit >= 12. or measured >= 12.:
                ranges.append(12.); status.append('clear_to_max_range')
            elif measured <= .15 or not math.isfinite(measured):
                ranges.append(None); status.append('invalid')
            else:
                ranges.append(float(measured)); status.append('hit')
        imu = np.array([roll, pitch, yaw])+rng.normal(0., .004, 3)+[0., 0., .002]
        packet = {'epoch': self.epoch, 'simulation_ns': stamp,
                  'release_simulation_ns': stamp+40_000_000,
                  'host_unix_ns': time.time_ns(), 'host_monotonic_ns': time.monotonic_ns(),
                  'robot': robot_id, 'frame': 'gravity-level body XY',
                  'angles_rad': angles.tolist(), 'ranges_m': ranges, 'beam_status': status,
                  'min_range_m': .15, 'max_range_m': 12., 'sensor_offset_body_m': offset.tolist(),
                  'noise': {'range_sigma_m': .012, 'bias_bound_m': .02, 'dropout_probability': .02},
                  'imu': {'rpy_rad': imu.tolist(), 'covariance': (np.eye(3)*.000032).tolist(),
                          'simulation_ns': stamp, 'epoch': self.epoch},
                  'body_height_m': float(position[2]+rng.normal(0., .004)),
                  'body_height_variance_m2': .004**2,
                  'height_source': 'simulated downward floor range'}
        self._packets[robot_id] = packet
        return copy.deepcopy(packet)
