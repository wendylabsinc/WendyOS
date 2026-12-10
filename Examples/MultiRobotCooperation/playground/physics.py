"""A bounded editable MuJoCo scene using existing Go2 gait and drone rotors."""
from __future__ import annotations

import copy
from dataclasses import dataclass
import hashlib
import math
from pathlib import Path
import time
import xml.etree.ElementTree as ET

import mujoco
import numpy as np
import yaml

from ground import physics as ground
from peer_awareness.physics import LANDMARKS, World as LidarWorld
from air_ground.physics import _verify_drone_assets
from drone_formation.model import build_xml, CF2_XML
from drone_formation.control import quat_to_matrix
from drone_formation.mavlink import MavlinkSwarmAdapter
from pymavlink.dialects.v20 import common as mav

TIMESTEP = .002
CAPABILITIES = {'go2': ['observe', 'hold', 'navigate', 'approach_peer', 'form_triangle'],
                'drone': ['observe', 'hold', 'navigate', 'takeoff', 'land', 'approach_peer', 'form_triangle']}
LANDMARK_COLORS = ('#d4a84b', '#a885d6', '#63b4bd', '#de8874', '#91b66a')


def landmark_metadata():
    result = []
    for box, color in zip(LANDMARKS, LANDMARK_COLORS):
        rgba = [int(color[i:i+2], 16)/255 for i in (1, 3, 5)]+[1.]
        result.append({'id': box['name'], 'label': box['name'].replace('_', ' '),
            'position_m': list(box['position']), 'half_size_m': list(box['half_size']),
            'yaw_rad': box['yaw'], 'geom_names': [box['name']], 'color': color, 'rgba': rgba})
    return result


class RevocableMavlinkAdapter(MavlinkSwarmAdapter):
    """Stop fences the exact sender, including packets queued before revocation."""
    def __init__(self, *args, **kwargs):
        self.revoked = set()
        super().__init__(*args, **kwargs)

    def revoke(self, system_id, sender, position):
        self.revoked.add((system_id, sender))
        vehicle = next(v for v in self.vehicles if v.system_id == system_id)
        if vehicle.armed:
            vehicle.mode, vehicle.offboard = 'failsafe_land', False
            vehicle.landing_xy, vehicle.reference = position[:2].copy(), position.copy()
            vehicle.last_rejection = 'operator/task authority revoked; landing only'

    def _setpoint(self, vehicle, message, sender, now):
        if (vehicle.system_id, sender) in self.revoked:
            return self._reject(vehicle, 'sender revoked; landing/disarm only')
        return super()._setpoint(vehicle, message, sender, now)

    def _command(self, index, message, sender, now, position):
        vehicle = self.vehicles[index]
        cleanup = message.command == mav.MAV_CMD_NAV_LAND or (
            message.command == mav.MAV_CMD_COMPONENT_ARM_DISARM and message.get_type() == 'COMMAND_LONG'
            and message.param1 == 0. and message.param2 == 0.)
        if (vehicle.system_id, sender) in self.revoked and not cleanup:
            previous, vehicle.peer = vehicle.peer, sender[:2]
            self.encoders[index].command_ack_send(message.command, mav.MAV_RESULT_DENIED, 0, 0, sender[2], sender[3])
            vehicle.peer = previous or sender[:2]
            return
        return super()._command(index, message, sender, now, position)


def compose(specs):
    assets = ground.DEFAULT_ASSETS
    ground._verify_assets(assets)
    root = ground._model_xml(assets, starts={}, walls=False)
    root.set('model', 'wendy_robot_playground')
    root.find('compiler').set('autolimits', 'true')
    root.find('option').set('integrator', 'Euler')
    world = root.find('worldbody')
    world.remove(world.find("geom[@name='red_target']"))
    for box, metadata in zip(LANDMARKS, landmark_metadata()):
        ET.SubElement(world, 'geom', name=box['name'], type='box',
            pos=' '.join(map(str, box['position'])), size=' '.join(map(str, box['half_size'])),
            euler=f"0 0 {box['yaw']}", rgba=' '.join(map(str, metadata['rgba'])))
    source = ET.parse(assets/'robot/go2.xml').getroot()
    for i, spec in enumerate(specs):
        if spec['kind'] != 'go2':
            continue
        prefix = spec['id']+'/'
        body = copy.deepcopy(source.find('worldbody/body'))
        for element in body.iter():
            if element.get('name'):
                element.set('name', prefix+element.get('name'))
            if element.tag == 'geom' and element.get('class') != 'visual':
                element.set('group', '3')
        color = '.18 .7 1 1' if i % 2 == 0 else '1 .65 .15 1'
        ET.SubElement(body, 'geom', name=prefix+'identity', type='box', size='.075 .035 .012',
                      pos='0 0 .075', group='2', contype='0', conaffinity='0', mass='0', rgba=color)
        world.append(body)
        for original in source.find('actuator'):
            actuator = copy.deepcopy(original)
            actuator.set('name', prefix+original.get('name'))
            actuator.set('joint', prefix+original.get('joint'))
            root.find('actuator').append(actuator)
    drones = [spec for spec in specs if spec['kind'] == 'drone']
    if drones:
        _verify_drone_assets()
        imported = ET.fromstring(build_xml(np.array([[*v['position'][:2], .0125] for v in drones])))
        classes = {element.get('class') for element in imported.iter('default') if element.get('class')}
        names = {}
        for element in imported.find('asset'):
            name = element.get('name') or Path(element.get('file', '')).stem
            names.setdefault(element.tag, {})[name] = 'air_'+name
            element.set('name', 'air_'+name)
            if element.get('file'):
                element.set('file', str((CF2_XML.parent/'assets'/element.get('file')).resolve()))
        for element in imported.iter():
            for key in ('class', 'childclass'):
                if element.get(key) in classes:
                    element.set(key, 'air_'+element.get(key))
            for key in ('mesh', 'material', 'texture'):
                if element.get(key) in names.get(key, {}):
                    element.set(key, names[key][element.get(key)])
        root.find('default').extend(list(imported.find('default')))
        root.find('asset').extend(list(imported.find('asset')))
        world.extend(list(imported.find('worldbody').findall('body')))
        root.find('actuator').extend(list(imported.find('actuator')))
        root.append(imported.find('sensor'))
    return mujoco.MjModel.from_xml_string(ET.tostring(root, encoding='unicode'))


@dataclass
class Drone:
    body_id: int
    root_q: int
    root_v: int
    actuators: np.ndarray
    system_id: int


class World:
    def __init__(self, specs, *, seed=79):
        self.specs = copy.deepcopy(specs)
        self.model = compose(specs)
        self.data = mujoco.MjData(self.model)
        self._view_data = mujoco.MjData(self.model)
        self.robots, self.ground_robots, self.drones = {}, {}, {}
        self._clock = time.monotonic
        self.seed, self.epoch, self._steps = seed, 0, 0
        with (ground.DEFAULT_ASSETS/'policy/mujoco.yaml').open() as f:
            joints = yaml.safe_load(f)['model_joint_names']
        for spec in specs:
            name = spec['id']
            if spec['kind'] == 'go2':
                policy = ground.WalkingPolicy(ground.DEFAULT_ASSETS)
                jids = [self.model.joint(f'{name}/{j}').id for j in joints]
                root = self.model.joint(f'{name}/root').id
                mapping = {int(self.model.actuator_trnid[a, 0]): a for a in range(self.model.nu)
                           if self.model.actuator_trntype[a] == mujoco.mjtTrn.mjTRN_JOINT}
                robot = ground._Robot(policy, self.model.body(f'{name}/base').id,
                    int(self.model.jnt_qposadr[root]), int(self.model.jnt_dofadr[root]),
                    self.model.jnt_qposadr[jids].copy(), self.model.jnt_dofadr[jids].copy(),
                    np.array([mapping[j] for j in jids]), self.model.jnt_actfrcrange[jids].copy(),
                    np.zeros(3), np.zeros(3), policy.default.copy())
                self.ground_robots[name] = robot
            else:
                i = len(self.drones)
                joint = self.model.joint(f'cf{i}_joint').id
                robot = Drone(self.model.body(f'cf{i}').id, int(self.model.jnt_qposadr[joint]),
                    int(self.model.jnt_dofadr[joint]), np.array([self.model.actuator(f'cf{i}_rotor{j}').id for j in range(4)]), i+1)
                self.drones[name] = robot
            self.robots[name] = robot
        self.mavlink = RevocableMavlinkAdapter(len(self.drones), ('127.0.0.1', 0)) if self.drones else None
        self._scene = None
        self.reset()

    def reset(self):
        self.epoch += 1
        self.mode, self._steps, self._last_clock = 'running', 0, self._clock()
        mujoco.mj_resetData(self.model, self.data)
        self._rngs = {spec['id']: np.random.default_rng(np.random.SeedSequence([self.seed, self.epoch, i])) for i, spec in enumerate(self.specs)}
        self._packets, self._drone_packets = {}, {}
        for spec in self.specs:
            robot = self.robots[spec['id']]
            x, y, yaw = spec['position']
            q = robot.root_q
            self.data.qpos[q:q+7] = [x, y, .34 if spec['kind'] == 'go2' else .0125, math.cos(yaw/2), 0., 0., math.sin(yaw/2)]
            if spec['kind'] == 'go2':
                self.data.qpos[robot.qaddr] = robot.policy.default
                robot.policy.reset()
                robot.command[:] = robot.applied[:] = 0.
                robot.received_clock = robot.received_sim = None
                robot.target = robot.policy.default.copy()
                robot.mode = 'standing'
        if self.mavlink:
            self.mavlink.reset()
        mujoco.mj_forward(self.model, self.data)

    def close(self):
        if self.mavlink:
            self.mavlink.close()

    def blueprint(self):
        value = {'schema': 'wendy.courtyard.blueprint.v1', 'frame': 'courtyard ENU floor origin',
                 'bounds': {'x': [-3.1, 3.1], 'y': [-2.25, 2.25]}, 'objects': copy.deepcopy(LANDMARKS)}
        value['id'] = hashlib.sha256(ground.compact_json(value)).hexdigest()
        return value

    def lidar_capture(self, robot_id):
        if robot_id not in self.ground_robots:
            raise ValueError('LiDAR belongs to ground robots')
        return LidarWorld.lidar_capture(self, robot_id)

    def drone_estimate(self, robot_id):
        robot = self.drones[robot_id]
        stamp = round(self.data.time*1e9)
        previous = self._drone_packets.get(robot_id)
        if previous and previous['simulation_ns'] == stamp:
            return copy.deepcopy(previous)
        rng = self._rngs[robot_id]
        q = robot.root_q
        quaternion = self.data.qpos[q+3:q+7].copy()
        packet = {'available': True, 'position_m': (self.data.qpos[q:q+3]+rng.normal(0., [.015, .015, .007])).tolist(),
                  'quaternion_wxyz': quaternion.tolist(), 'yaw': math.atan2(2*(quaternion[0]*quaternion[3]+quaternion[1]*quaternion[2]), 1-2*(quaternion[2]**2+quaternion[3]**2)),
                  'covariance': np.diag([.000625, .000625, .000149]).tolist(),
                  'source': 'simulated noisy GNSS; simulated attitude sensor',
                  'epoch': self.epoch, 'simulation_ns': stamp, 'host_monotonic_ns': time.monotonic_ns(),
                  'host_unix_ns': time.time_ns()}
        self._drone_packets[robot_id] = packet
        return copy.deepcopy(packet)

    def command(self, robot_id, vx, vy, wz):
        if robot_id not in self.ground_robots:
            raise ValueError('drone commands must use MAVLink')
        ground.World.command(self, robot_id, vx, vy, wz)

    def stop(self, robot_id=None):
        for name, robot in self.ground_robots.items():
            if robot_id is None or name == robot_id:
                robot.command[:] = 0.
                robot.received_clock = robot.received_sim = None

    def revoke_flight(self, robot_id, sender):
        robot = self.drones[robot_id]
        self.mavlink.revoke(robot.system_id, sender, self.data.qpos[robot.root_q:robot.root_q+3].copy())

    def step(self):
        now = self._clock()
        if not np.isfinite(self.data.qpos).all() or not np.isfinite(self.data.qvel).all():
            raise ValueError('nonfinite physical state')
        for name, robot in self.ground_robots.items():
            if now < self._last_clock or robot.received_clock is None or now-robot.received_clock >= .2 or self.data.time-robot.received_sim >= .2:
                robot.command[:] = 0.
            rotation = self.data.xmat[robot.body_id].reshape(3, 3)
            if self.data.time > .5 and (self.data.qpos[robot.root_q+2] < .13 or rotation[2, 2] < .35):
                robot.mode = 'fallen'; self.stop(name); robot.applied[:] = 0.
            robot.applied += np.clip(robot.command-robot.applied, -np.array([1., 1., 2.])*TIMESTEP, np.array([1., 1., 2.])*TIMESTEP)
            q, dq = self.data.qpos[robot.qaddr], self.data.qvel[robot.vaddr]
            if robot.mode == 'fallen':
                torque = -2*dq
            else:
                if self._steps % round(robot.policy.period/TIMESTEP) == 0:
                    robot.target = robot.policy.targets(self.data.qvel[robot.root_v+3:robot.root_v+6], rotation.T@np.array([0., 0., -1.]), robot.applied, q, dq)
                torque = robot.policy.kp*(robot.target-q)-robot.policy.kd*dq
                robot.mode = 'moving' if np.linalg.norm(robot.applied) > .01 else 'standing'
            self.data.ctrl[robot.actuators] = np.clip(torque, robot.torque_ranges[:, 0], robot.torque_ranges[:, 1])
        if self.mavlink:
            values = list(self.drones.values())
            position = np.array([self.data.qpos[r.root_q:r.root_q+3] for r in values])
            quaternion = np.array([self.data.qpos[r.root_q+3:r.root_q+7] for r in values])
            velocity = np.array([self.data.qvel[r.root_v:r.root_v+3] for r in values])
            rates = np.array([self.data.qvel[r.root_v+3:r.root_v+6] for r in values])
            rotors, _ = self.mavlink.update(TIMESTEP, float(self.data.time), position, velocity, quat_to_matrix(quaternion), rates, now=now)
            for i, robot in enumerate(values):
                self.data.ctrl[robot.actuators] = rotors[i]
        mujoco.mj_step(self.model, self.data)
        self._steps += 1
        self._last_clock = now

    def scene(self):
        if self._scene is None:
            value = ground.export_scene(self.model)
            value['robot_bodies'] = {name: robot.body_id for name, robot in self.robots.items()}
            value['bounds'] = self.blueprint()['bounds']
            value['landmarks'] = landmark_metadata()
            value.pop('id', None)
            value['id'] = hashlib.sha256(ground.compact_json(value)).hexdigest()
            self._scene = value
        return copy.deepcopy(self._scene)

    def snapshot(self):
        self._view_data.qpos[:] = self.data.qpos
        mujoco.mj_kinematics(self.model, self._view_data)
        robots = {}
        for spec in self.specs:
            robot = self.robots[spec['id']]
            q = robot.root_q
            robots[spec['id']] = {**copy.deepcopy(spec), 'position': self.data.qpos[q:q+3].tolist(),
                'quaternion_wxyz': self.data.qpos[q+3:q+7].tolist(), 'body_id': robot.body_id,
                'mode': robot.mode if spec['kind'] == 'go2' else self.mavlink.vehicles[robot.system_id-1].mode}
        return {'time': float(self.data.time), 'epoch': self.epoch, 'robots': robots,
                'body_positions': ground.numbers(self._view_data.xpos),
                'body_quaternions_xyzw': ground.xyzw(self._view_data.xquat)}
