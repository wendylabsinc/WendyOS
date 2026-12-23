"""Editable simulator and bounded prompt actions. No hardware connections."""
from __future__ import annotations

import copy
import math
import socket
import threading
import time
import uuid

import numpy as np
from pymavlink.dialects.v20 import common as mav

from air_ground.localization import BlueprintLocalizer, wrap
from air_ground.planning import GroundPlanner
from .physics import CAPABILITIES, TIMESTEP, World, landmark_metadata
from .formation import triangle_goals


class Cancelled(RuntimeError):
    pass


class DroneClient:
    """One external sender, distinct MAVLink system ID, measured task feedback."""
    def __init__(self, port, system_id, pose, authority, admit):
        self.socket = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
        self.socket.bind(('127.0.0.1', 0)); self.socket.connect(('127.0.0.1', port))
        self.socket.setblocking(False)
        self.mav = mav.MAVLink(self, srcSystem=241, srcComponent=190)
        self.system_id, self.pose, self.authority, self.admit = system_id, pose, authority, admit
        self.started = time.monotonic()
        self.next_stream = self.next_heartbeat = self.started
        self.target, self.velocity, self.acks, self.heartbeat = None, np.zeros(3), [], None
        self.landing = self.armed_requested = False
        self.ownership_requested = self.released = False
        self.commanded_travel_m = 0.
        self.sender = (*self.socket.getsockname(), 241, 190)

    def write(self, data):
        self.socket.send(data)

    @staticmethod
    def ned(point):
        return [point[1], point[0], -point[2]]

    def pump(self):
        if not self.landing:
            self.authority()
        now = time.monotonic()
        if now >= self.next_heartbeat:
            self.admit(lambda: self.mav.heartbeat_send(mav.MAV_TYPE_GCS, mav.MAV_AUTOPILOT_INVALID, 0, 0, mav.MAV_STATE_ACTIVE), self.landing)
            self.next_heartbeat = now+.4
        if self.target is not None and now >= self.next_stream:
            stamp = int((now-self.started)*1000) % 2**32
            def send_target():
                self.ownership_requested = True
                self.mav.set_position_target_local_ned_send(stamp, self.system_id, 1, mav.MAV_FRAME_LOCAL_NED,
                    0xDC0, *self.ned(self.target), *self.ned(self.velocity), 0., 0., 0., 0., 0.)
            self.admit(send_target, False)
            self.next_stream = now+.04
        for _ in range(128):
            try: packet = self.socket.recv(8192)
            except BlockingIOError: break
            for message in mav.MAVLink(None).parse_buffer(packet) or []:
                if message.get_srcSystem() != self.system_id or message.get_srcComponent() != 1:
                    continue
                if message.get_type() == 'COMMAND_ACK' and message.target_system == 241 and message.target_component == 190:
                    self.acks.append((message.command, message.result))
                elif message.get_type() == 'HEARTBEAT':
                    self.heartbeat = bool(message.base_mode & mav.MAV_MODE_FLAG_SAFETY_ARMED), now
        time.sleep(.003)

    def command(self, command, p1=0., point=None):
        cleanup = command == mav.MAV_CMD_NAV_LAND or command == mav.MAV_CMD_COMPONENT_ARM_DISARM and p1 == 0.
        if self.landing and not cleanup:
            raise Cancelled('landing cleanup cannot restore flight authority')
        self.acks.clear()
        def send_command():
            if not cleanup: self.ownership_requested = True
            if point is None:
                self.mav.command_long_send(self.system_id, 1, command, 0, p1, 0., 0., 0., 0., 0., 0.)
            else:
                p = self.ned(point)
                self.mav.command_int_send(self.system_id, 1, mav.MAV_FRAME_LOCAL_NED, command, 0, 0,
                                         0., 0., 0., math.nan, round(p[0]*1e4), round(p[1]*1e4), p[2])
        self.admit(send_command, self.landing and cleanup)
        deadline = time.monotonic()+3.
        while time.monotonic() < deadline:
            self.pump()
            for received, result in self.acks:
                if received == command:
                    if result != mav.MAV_RESULT_ACCEPTED:
                        raise RuntimeError(f'MAVLink command {command} rejected: {result}')
                    if command == mav.MAV_CMD_COMPONENT_ARM_DISARM and p1 == 0.: self.released = True
                    return
        raise RuntimeError('MAVLink acknowledgement timed out')

    def wait(self, seconds):
        deadline = time.monotonic()+seconds
        while time.monotonic() < deadline:
            self.pose(); self.pump()

    def takeoff(self, altitude):
        home = self.pose()
        if home[2] > .1:
            raise ValueError('takeoff requires a measured landed position')
        self.target = home.copy(); self.target[2] = altitude
        self.wait(1.3)
        self.command(mav.MAV_CMD_DO_SET_MODE, mav.MAV_MODE_FLAG_GUIDED_ENABLED)
        self.armed_requested = True
        self.command(mav.MAV_CMD_COMPONENT_ARM_DISARM, 1.)
        self.command(mav.MAV_CMD_NAV_TAKEOFF, point=self.target)
        deadline = time.monotonic()+10.
        while time.monotonic() < deadline:
            self.pump()
            if abs(self.pose()[2]-altitude) < .09:
                return home
        raise RuntimeError('takeoff not confirmed by measured altitude')

    def goto(self, goal):
        goal = np.asarray(goal, dtype=float)
        self.target = self.pose()
        previous, deadline = time.monotonic(), time.monotonic()+25.
        while time.monotonic() < deadline:
            now = time.monotonic(); dt = min(now-previous, .05); previous = now
            delta = goal-self.target; distance = float(np.linalg.norm(delta))
            self.velocity = delta/max(distance, 1e-9)*min(.45, distance/max(dt, .001))
            self.target += self.velocity*dt
            self.commanded_travel_m += float(np.linalg.norm(self.velocity))*dt
            if self.commanded_travel_m > 15.: raise ValueError('flight travel budget exhausted')
            self.pump()
            if np.linalg.norm(self.pose()-goal) < .05 and np.linalg.norm(self.target-goal) < .02:
                self.target, self.velocity = goal.copy(), np.zeros(3)
                return
        raise RuntimeError('flight waypoint deadline exhausted')

    def land(self):
        self.landing, self.target, self.velocity = True, None, np.zeros(3)
        position = self.pose()
        if position[2] < .08:
            # Prestream already claims a sender, even before arming. Release it.
            self.command(mav.MAV_CMD_COMPONENT_ARM_DISARM, 0.)
            return
        position[2] = .0125
        self.command(mav.MAV_CMD_NAV_LAND, point=position)
        requested, deadline = time.monotonic(), time.monotonic()+15.
        while time.monotonic() < deadline:
            self.pump()
            if self.heartbeat and self.heartbeat[1] >= requested and not self.heartbeat[0] and self.pose()[2] < .08:
                self.command(mav.MAV_CMD_COMPONENT_ARM_DISARM, 0.)
                return
        raise RuntimeError('landing not confirmed; scene remains locked')

    def close(self):
        self.socket.close()


class Runtime:
    def __init__(self, specs=None):
        self.lock = threading.RLock()
        self.quit = threading.Event()
        self.threads, self.flight_threads = [], []
        self.tasks, self.active, self.clients = {}, {}, {}
        self.generation, self.scene_revision = uuid.uuid4().hex, 1
        self.specs = copy.deepcopy(specs if specs is not None else [
            {'id': 'go2-1', 'name': 'Scout', 'kind': 'go2', 'position': [-2., -1., 0.]},
            {'id': 'drone-1', 'name': 'Aerial scout', 'kind': 'drone', 'position': [0., -1., 0.]}])
        self.world = World(self.specs)
        self.blueprint = self.world.blueprint()
        self.planner = GroundPlanner(self.blueprint, clearance=.45)
        flight_map = copy.deepcopy(self.blueprint)
        self.flight_guard_bounds = {key: [limits[0]+.18, limits[1]-.18] for key, limits in self.blueprint['bounds'].items()}
        flight_map['bounds'] = {key: [limits[0]+.10, limits[1]-.10] for key, limits in self.flight_guard_bounds.items()}
        self.flight_planner = GroundPlanner(flight_map, resolution=.10, clearance=.38)
        self.estimates, self.scans = {}, {}
        self.error, self.cleanup = None, set()

    def catalog(self):
        return {'max_robots': 6, 'robots': [
            {'kind': 'go2', 'label': 'Unitree Go2', 'description': 'Pinned ONNX walking policy, joint torque physics and noisy LiDAR.', 'capabilities': CAPABILITIES['go2']},
            {'kind': 'drone', 'label': 'Crazyflie drone', 'description': 'Four physical rotors controlled through loopback MAVLink; bounded flights with measured landing confirmation.', 'capabilities': CAPABILITIES['drone']} ]}

    def start(self):
        if self.threads:
            return
        self.threads = [threading.Thread(target=target, daemon=True) for target in (self.run, self.sensors)]
        for thread in self.threads: thread.start()

    def close(self):
        self.stop()
        # Permit bounded autonomous landing cleanup while physics still runs.
        for thread in self.flight_threads: thread.join(17)
        self.quit.set()
        for thread in self.threads: thread.join(3)
        with self.lock: self.world.close()

    def _airborne(self, name):
        estimate = self.estimates.get(name, {})
        return (name in self.cleanup or name in self.active or
                estimate.get('available', False) and estimate['position_m'][2] > .1)

    def _can_edit(self):
        return not self.active and not self.cleanup and not self.clients and not any(self._airborne(v['id']) for v in self.specs if v['kind'] == 'drone')

    def _rebuild(self, specs):
        if not self._can_edit():
            raise ValueError('finish or stop tasks and wait for drones to land before editing the scene')
        replacement = World(specs)
        previous = self.world
        self.generation = uuid.uuid4().hex
        self.scene_revision += 1
        self.world, self.specs = replacement, copy.deepcopy(specs)
        self.estimates, self.scans, self.error = {}, {}, None
        previous.close()

    def _placement(self, requested=None):
        candidates = [requested] if requested is not None else [[x, y, 0.] for y in (-1.1, 1.1) for x in (-2.1, 0., 2.1)]
        for value in candidates:
            if (not isinstance(value, list) or len(value) != 3 or any(isinstance(v, bool) or not isinstance(v, (int, float)) or not math.isfinite(v) for v in value)):
                raise ValueError('spawn position must be finite [x,y,yaw]')
            if abs(value[0]) > 2.6 or abs(value[1]) > 1.8 or abs(value[2]) > math.pi:
                continue
            if any(np.linalg.norm(np.asarray(value[:2])-v['position'][:2]) < 1.25 for v in self.specs):
                continue
            return list(map(float, value))
        raise ValueError('no free spawn slot; provide a clear position or remove a robot')

    def spawn(self, spec):
        with self.lock:
            if not isinstance(spec, dict) or set(spec)-{'kind', 'name', 'position'}:
                raise ValueError('spawn accepts kind, name and optional position')
            kind, name = spec.get('kind'), spec.get('name', '')
            if kind not in CAPABILITIES or not isinstance(name, str) or not 1 <= len(name.strip()) <= 60:
                raise ValueError('choose Go2 or drone and a name of 1..60 characters')
            if len(self.specs) >= 6: raise ValueError('scene permits at most six robots')
            if any(v['name'].casefold() == name.strip().casefold() for v in self.specs):
                raise ValueError('robot names must be distinct')
            value = {'id': kind+'-'+uuid.uuid4().hex[:8], 'name': name.strip(), 'kind': kind, 'position': self._placement(spec.get('position'))}
            self._rebuild(self.specs+[value])
            return {'id': value['id'], 'scene_revision': self.scene_revision, 'generation': self.generation,
                    'message': 'Scene rebuilt; all configured robots reset to their spawn positions.'}

    def remove(self, robot_id):
        with self.lock:
            if robot_id not in {v['id'] for v in self.specs}: raise ValueError('unknown robot')
            self._rebuild([v for v in self.specs if v['id'] != robot_id])
            return {'removed': robot_id, 'scene_revision': self.scene_revision, 'generation': self.generation}

    def reset(self):
        with self.lock:
            self._rebuild(self.specs)
            return {'scene_revision': self.scene_revision, 'generation': self.generation}

    def stop(self):
        with self.lock:
            self.generation = uuid.uuid4().hex
            self.world.stop()
            for identity, client in self.clients.items():
                self.world.revoke_flight(self.tasks[identity]['robot_id'], client.sender)
            for task in self.tasks.values():
                if task['state'] != 'running': continue
                task.update(state='cancelled', phase='stopped', error='operator Stop revoked authority')
                if task['kind'] == 'drone': self.cleanup.add(task['robot_id'])
            self.active.clear()
            return {'generation': self.generation, 'landing_cleanup': sorted(self.cleanup)}

    def _estimate(self, robot_id):
        value = self.estimates.get(robot_id, {})
        if not value.get('available') or value.get('scene_revision') != self.scene_revision:
            raise ValueError('waiting for a current measured position')
        if (not 0 <= round(self.world.data.time*1e9)-value['simulation_ns'] <= 900_000_000
                or not 0 <= time.monotonic_ns()-value['host_monotonic_ns'] <= 1_500_000_000):
            raise ValueError('measured position is stale')
        return value

    def context(self):
        with self.lock:
            robots = []
            for spec in self.specs:
                try: estimate = copy.deepcopy(self._estimate(spec['id']))
                except ValueError as error: estimate = {'available': False, 'reason': str(error)}
                robots.append({'id': spec['id'], 'name': spec['name'], 'kind': spec['kind'],
                    'capabilities': CAPABILITIES[spec['kind']], 'estimate': estimate,
                    'airborne': spec['kind'] == 'drone' and self._airborne(spec['id'])})
            return {'generation': self.generation, 'scene_revision': self.scene_revision,
                'robots': robots, 'landmarks': landmark_metadata(), 'scene_bounds': copy.deepcopy(self.blueprint['bounds']),
                'transport': 'Local simulator sensor estimates; playground is not connected to WendyNet mesh',
                'flight_behavior': 'One drone flight at a time. Bounded flights return to measured launch and land before completion.'}

    def scene(self):
        with self.lock:
            result = self.world.scene(); result['scene_revision'] = self.scene_revision
            return result

    def state(self):
        with self.lock:
            result = self.world.snapshot()
            context = self.context()
            for robot in context['robots']:
                result['robots'][robot['id']].update(estimate=robot['estimate'], airborne=robot['airborne'], capabilities=robot['capabilities'])
            result.update(generation=self.generation, scene_revision=self.scene_revision,
                mode='fault' if self.error else 'running' if self.active else 'ready', error=self.error,
                can_edit=self._can_edit(), landing_cleanup=sorted(self.cleanup),
                tasks=copy.deepcopy(list(self.tasks.values())[-60:]), transport=context['transport'])
            return result

    def task(self, task_id):
        with self.lock: return copy.deepcopy(self.tasks[task_id])

    def _validate_plan(self, plan):
        if not isinstance(plan, dict) or not isinstance(plan.get('actions'), list) or len(plan['actions']) > 6:
            raise ValueError('plan requires at most six actions')
        timeout = plan.get('timeout_s', 60.)
        if isinstance(timeout, bool) or not isinstance(timeout, (int, float)) or not math.isfinite(timeout) or not 1 <= timeout <= 90:
            raise ValueError('plan timeout must be 1..90 seconds')
        robots = {v['id']: v for v in self.specs}; seen = set(); validated = []
        landmarks = {v['name']: v for v in self.blueprint['objects']}
        formation = None
        if any(isinstance(a, dict) and a.get('action') == 'form_triangle' for a in plan['actions']):
            if len(plan['actions']) != 3 or any(not isinstance(a, dict) or a.get('action') != 'form_triangle' for a in plan['actions']):
                raise ValueError('a triangle requires exactly three formation actions and no other actions')
            if self.active or self.clients or self.cleanup: raise ValueError('finish current movement before forming a triangle')
            names = [a.get('robot_id') for a in plan['actions']]
            if any(name not in robots for name in names) or len(set(names)) != 3: raise ValueError('triangle needs three distinct scene robots')
            spacing = plan['actions'][0].get('spacing_m', 2.)
            if any(a.get('spacing_m', 2.) != spacing for a in plan['actions']): raise ValueError('triangle spacing must match for all three robots')
            members = [{**robots[name], 'position_m': self._estimate(name)['position_m']} for name in names]
            formation = triangle_goals(self.blueprint, members, spacing,
                [self._estimate(name)['position_m'] for name in robots if name not in names])
        flight_reserved = bool(self.clients) or any(robots[name]['kind'] == 'drone' for name in self.active)
        for action in plan['actions']:
            if not isinstance(action, dict) or set(action)-{'robot_id', 'action', 'target', 'altitude_m', 'duration_s', 'land_at_target', 'spacing_m'}:
                raise ValueError('unknown action field')
            name, verb = action.get('robot_id'), action.get('action')
            if name not in robots or name in seen:
                raise ValueError('each action needs one distinct idle scene robot')
            kind = robots[name]['kind']
            if name in self.active and not (kind == 'drone' and verb == 'land'):
                raise ValueError('robot already has an active task; Stop or land before changing it')
            if verb not in CAPABILITIES[kind]: raise ValueError('action exceeds robot capabilities')
            if self.cleanup: raise ValueError('wait for landing cleanup before new tasks')
            if kind == 'drone' and verb not in ('observe', 'land'):
                if flight_reserved: raise ValueError('only one drone flight at a time; wait for landing before starting another')
                flight_reserved = True
            if kind == 'go2' and verb not in ('observe', 'hold') and any(
                    task['kind'] == 'drone' and task['action'] in ('approach_peer', 'form_triangle') and task['state'] == 'running' for task in self.tasks.values()):
                raise ValueError('ground robots must remain stationary during a peer-relative drone flight')
            if any(t['action'] == 'form_triangle' and t['state'] == 'running' for t in self.tasks.values()) and verb != 'observe':
                raise ValueError('wait for the active triangle formation to finish')
            seen.add(name)
            item = copy.deepcopy(action)
            if verb == 'navigate':
                target = action.get('target', {})
                if set(target) != {'landmark'} or target['landmark'] not in landmarks:
                    raise ValueError('navigate requires one known landmark')
            elif verb == 'approach_peer':
                target = action.get('target', {})
                allowed = {'peer', 'relation', 'distance_m'} if kind == 'drone' else {'peer'}
                if not isinstance(target, dict) or set(target)-allowed or 'peer' not in target or target['peer'] not in robots or target['peer'] == name:
                    raise ValueError('approach requires a different scene peer')
                self._estimate(target['peer'])
                if kind == 'drone':
                    relation, distance = target.get('relation', 'near'), target.get('distance_m', 1.5)
                    if relation not in ('near', 'ahead', 'behind', 'left', 'right'): raise ValueError('unknown peer-relative direction')
                    if isinstance(distance, bool) or not isinstance(distance, (int, float)) or not math.isfinite(distance) or not 1. <= distance <= 3.:
                        raise ValueError('peer-relative distance must be 1..3 metres')
                    item['target'] = {**target, 'relation': relation, 'distance_m': float(distance)}
                    ground_motion = any(t['kind'] == 'go2' and t['state'] == 'running' and t['action'] not in ('hold', 'observe') for t in self.tasks.values())
                    ground_motion |= any(robots.get(a.get('robot_id'), {}).get('kind') == 'go2' and a.get('action') not in ('observe', 'hold') for a in plan['actions'] if isinstance(a, dict))
                    if ground_motion: raise ValueError('finish ground movement before a peer-relative drone flight')
            elif 'target' in action: raise ValueError('this action does not accept a target')
            if 'spacing_m' in action and verb != 'form_triangle': raise ValueError('spacing_m belongs to form_triangle only')
            if 'land_at_target' in action and (kind != 'drone' or verb != 'approach_peer' or not isinstance(action['land_at_target'], bool)):
                raise ValueError('land_at_target is a boolean for drone peer approaches only')
            altitude, duration = action.get('altitude_m', 1.8), action.get('duration_s', 3.)
            if any(isinstance(v, bool) or not isinstance(v, (int, float)) or not math.isfinite(v) for v in (altitude, duration)):
                raise ValueError('action bounds must be finite')
            if not 1.6 <= altitude <= 2.8 or not 1 <= duration <= 10: raise ValueError('altitude/duration exceeds bounded action limits')
            if verb != 'observe': self._estimate(name)
            item.update(kind=kind, altitude_m=float(altitude), duration_s=float(duration), timeout_s=float(timeout))
            if formation:
                item.update(formation_goal_m=formation['goals'][name], spacing_m=formation['spacing_m'],
                            arrival_tolerance_m=formation['arrival_tolerance_m'])
            if kind == 'drone' and verb == 'approach_peer':
                goal = self._peer_goal(item, self._estimate(name)['position_m'])
                self._flight_clear(name, goal)
            validated.append(item)
        return validated

    def submit_plan(self, plan, prompt_id, generation):
        with self.lock:
            if generation != self.generation or self.quit.is_set(): raise PermissionError('prompt generation was revoked')
            if self.error: raise ValueError(self.error)
            if len(self.tasks) >= 300: raise ValueError('task history full; restart playground')
            actions = self._validate_plan(plan)
            identities = []
            for action in actions:
                identity = uuid.uuid4().hex; name = action['robot_id']
                task = {**action, 'id': identity, 'task_id': identity, 'prompt_id': prompt_id, 'generation': generation,
                    'state': 'running', 'phase': 'starting', 'started': time.monotonic(),
                    'started_simulation_s': float(self.world.data.time), 'route': [], 'next_plan': 0.,
                    'traveled_m': 0., 'commanded_travel_m': 0., 'last_control': float(self.world.data.time)}
                self.tasks[identity] = task; identities.append(identity)
                if action['action'] == 'observe':
                    task.update(state='succeeded', phase='observed', result=self.context())
                    continue
                if action['kind'] == 'drone' and action['action'] == 'land' and name in self.active:
                    owner = self.tasks[self.active[name]]
                    owner['land_requested'] = True
                    owner['landing_receipt'] = identity
                    task.update(phase='waiting for existing flight owner to land', landing_owner=owner['id'])
                    self.cleanup.add(name)
                    if owner['id'] in self.clients:
                        self.world.revoke_flight(name, self.clients[owner['id']].sender)
                    continue
                self.active[name] = identity
                if action['kind'] == 'drone':
                    thread = threading.Thread(target=self.fly, args=(identity,), daemon=True)
                    self.flight_threads.append(thread); thread.start()
            if actions and actions[0]['action'] == 'form_triangle':
                ordered = sorted(identities, key=lambda identity: self.tasks[identity]['kind'] == 'drone')
                for index, identity in enumerate(ordered):
                    self.tasks[identity].update(wait_for=ordered[:index], formation_ids=ordered,
                        land_at_target=self.tasks[identity]['kind'] == 'drone')
            return {'task_ids': identities, 'generation': generation}

    def _finish(self, task, state='succeeded', **values):
        if task['state'] == 'cancelled' or task['generation'] != self.generation:
            state = 'cancelled'
        task.update(state=state, **values)
        if self.active.get(task['robot_id']) == task['id']: self.active.pop(task['robot_id'], None)
        self.world.stop(task['robot_id'])
        if state in ('failed', 'cancelled'):
            for identity in task.get('formation_ids', []):
                sibling = self.tasks[identity]
                if sibling['state'] != 'running': continue
                sibling.update(state='cancelled', phase='formation stopped', error='formation participant '+task['robot_id']+' did not complete')
                self.active.pop(sibling['robot_id'], None)
                self.world.stop(sibling['robot_id'])
                if sibling['kind'] == 'drone':
                    self.cleanup.add(sibling['robot_id'])
                    if identity in self.clients: self.world.revoke_flight(sibling['robot_id'], self.clients[identity].sender)

    def _authority(self, task):
        if task['generation'] != self.generation or task['state'] != 'running' or self.quit.is_set():
            raise Cancelled('task authority revoked')
        if task.get('land_requested'): raise Cancelled('landing requested')
        if time.monotonic()-task['started'] > task['timeout_s'] or self.world.data.time-task['started_simulation_s'] > task['timeout_s']:
            raise TimeoutError('task time budget exhausted')

    def _waiting(self, task):
        dependencies = [self.tasks[identity] for identity in task.get('wait_for', [])]
        if any(t['state'] in ('failed', 'cancelled') for t in dependencies): raise ValueError('formation participant did not arrive; remaining movement cancelled')
        return any(t['state'] != 'succeeded' for t in dependencies)

    def _formation_receipt(self, task):
        members = [self.tasks[identity] for identity in task['formation_ids']]
        poses = {t['robot_id']: np.asarray(self._estimate(t['robot_id'])['position_m'][:2]) for t in members}
        errors = {t['robot_id']: float(np.linalg.norm(poses[t['robot_id']]-t['formation_goal_m'])) for t in members}
        distances = [{'robots': [a['robot_id'], b['robot_id']], 'distance_m': float(np.linalg.norm(poses[a['robot_id']]-poses[b['robot_id']]))}
                     for i, a in enumerate(members) for b in members[i+1:]]
        position_tolerance = task['arrival_tolerance_m']+.08
        spacing_tolerance = 2*task['arrival_tolerance_m']+.10
        if max(errors.values()) > position_tolerance or any(abs(v['distance_m']-task['spacing_m']) > spacing_tolerance for v in distances):
            raise ValueError('measured formation exceeds placement tolerance; exact spacing was not achieved')
        return {'formation': 'triangle', 'requested_spacing_m': task['spacing_m'], 'position_errors_m': errors,
                'pair_distances': distances, 'position_tolerance_m': position_tolerance, 'spacing_tolerance_m': spacing_tolerance}

    def control(self):
        for name, identity in list(self.active.items()):
            task = self.tasks[identity]
            if task['kind'] != 'go2': continue
            try:
                self._authority(task)
                if self._waiting(task):
                    self.world.stop(name); task['phase'] = 'waiting for preceding formation member'; continue
                estimate = self._estimate(name); scan = self.scans[name]
                if scan['body_height_m'] < .15 or max(abs(v) for v in scan['imu']['rpy_rad'][:2]) > .6: raise ValueError('unsafe measured posture')
                if task['action'] == 'hold':
                    self.world.stop(name); task['phase'] = 'holding'
                    if self.world.data.time-task['started_simulation_s'] >= task['duration_s']: self._finish(task, phase='held')
                    continue
                pose = np.array([*estimate['position_m'][:2], estimate['yaw']])
                if 'last_pose' in task:
                    displacement = float(np.linalg.norm(pose[:2]-task['last_pose']))
                    if displacement > .5: raise ValueError('localization discontinuity')
                    task['traveled_m'] += displacement
                task['last_pose'] = pose[:2].tolist()
                if task['traveled_m'] > 12. or task['commanded_travel_m'] > 15.: raise ValueError('travel budget exhausted')
                peers = [self._estimate(other['id']) for other in self.specs if other['id'] != name]
                dynamic = [{'position_m': peer['position_m'][:2], 'radius_m': 1.1} for peer in peers]
                for other_task in self.tasks.values():
                    if other_task['kind'] == 'drone' and (other_task['state'] == 'running' or other_task['id'] in self.clients) and 'launch_position_m' in other_task:
                        dynamic.append({'position_m': other_task['launch_position_m'][:2], 'radius_m': 1.1})
                target = (np.array(task['formation_goal_m']) if task['action'] == 'form_triangle' else
                          np.array(self._estimate(task['target']['peer'])['position_m'][:2]) if task['action'] == 'approach_peer' else
                          np.array(next(v['position'][:2] for v in self.blueprint['objects'] if v['name'] == task['target']['landmark'])))
                delta = target-pose[:2]; distance = float(np.linalg.norm(delta)); task['distance_m'] = distance
                standoff = 0. if task['action'] == 'form_triangle' else 1.25 if task['action'] == 'approach_peer' else 1.05
                if distance <= (task['arrival_tolerance_m'] if task['action'] == 'form_triangle' else standoff+.23):
                    result = {'arrived': True, 'item_transferred': False, 'distance_m': distance}
                    if task['action'] == 'form_triangle' and task['formation_ids'][-1] == identity: result.update(self._formation_receipt(task))
                    self._finish(task, phase='arrived', result=result); continue
                now = float(self.world.data.time)
                if now >= task['next_plan'] or not task['route']:
                    task['route'] = self.planner.route(pose[:2], target, scan, pose, standoff=standoff, dynamic_obstacles=dynamic)
                    if task['action'] == 'form_triangle': task['route'].append(target.tolist())
                    task['waypoint'], task['next_plan'] = 1, now+.45
                route = task['route']
                while task['waypoint'] < len(route)-1 and np.linalg.norm(np.asarray(route[task['waypoint']])-pose[:2]) < .35: task['waypoint'] += 1
                delta = np.asarray(route[min(task['waypoint'], len(route)-1)])-pose[:2]
                heading = float(wrap(math.atan2(delta[1], delta[0])-pose[2]))
                ranges = np.array([np.inf if v is None else v for v in scan['ranges_m']]); front = np.abs(scan['angles_rad']) < .4
                if ranges.min() < .3: raise ValueError('obstacle clearance exhausted')
                clear = np.count_nonzero(np.isfinite(ranges[front])) >= math.ceil(np.count_nonzero(front)*.6) and ranges[front].min() > .65
                vx = min(.45, max(.3, float(np.linalg.norm(delta))*.9)) if clear and abs(heading) < .5 else 0.
                # The pinned Go2 gait stalls below 0.3 m/s. Keep its tested
                # walking command and use the measured arrival gate to stop.
                if task['action'] == 'form_triangle' and distance < .6: vx = min(vx, .3)
                # Other robots are dynamic obstacles, using estimates only.
                for obstacle in dynamic:
                    if np.linalg.norm(np.asarray(obstacle['position_m'])-pose[:2]) < 1.0: vx = 0.
                task['commanded_travel_m'] += vx*max(0., now-task['last_control']); task['last_control'] = now
                task['phase'] = 'approaching' if vx else 'holding or turning with measured clearance'
                self.world.command(name, vx, 0., float(np.clip(heading*1.8, -.6, .6)))
            except Exception as error:
                self._finish(task, 'cancelled' if isinstance(error, Cancelled) else 'failed', phase='stopped', error=str(error))

    def _flight_goal(self, name, landmark, home, altitude):
        box = next(v for v in self.blueprint['objects'] if v['name'] == landmark)
        center = np.array(box['position'][:2]); direction = np.asarray(home[:2])-center
        radius = float(np.linalg.norm(box['half_size'][:2]))+.9
        bearing = math.atan2(direction[1], direction[0])
        candidates = [center+radius*np.array([math.cos(angle), math.sin(angle)])
                      for angle in bearing+np.arange(12)*2*math.pi/12]
        candidates.sort(key=lambda point: float(np.linalg.norm(point-np.asarray(home[:2]))))
        deadline = time.monotonic()+.45
        reason = 'no clear viewpoint within the surveyed flight area'
        for point in candidates:
            if time.monotonic() > deadline:
                reason = 'bounded viewpoint planning budget exhausted'; break
            # Missing observations are not evidence that a different viewpoint
            # is clear. All peers must remain current throughout the search.
            for spec in self.specs: self._estimate(spec['id'])
            goal = np.r_[point, altitude]
            try:
                self._flight_route(name, home, goal)
                return goal
            except ValueError as error:
                reason = str(error)
        raise ValueError('no reachable clear approach to '+landmark+': '+reason)

    def _peer_goal(self, task, observer):
        target = task['target']; peer = self._estimate(target['peer'])
        center = np.asarray(peer['position_m'][:2], dtype=float)
        relation, distance = target.get('relation', 'near'), target.get('distance_m', 1.5)
        if relation == 'near':
            direction = np.asarray(observer[:2])-center
            if np.linalg.norm(direction) < .1: raise ValueError('peer direction is ambiguous at overlapping positions')
            direction /= np.linalg.norm(direction)
        else:
            yaw = peer.get('yaw')
            if not isinstance(yaw, (int, float)) or not math.isfinite(yaw): raise ValueError('peer heading is unavailable')
            angle = yaw+{'ahead': 0., 'behind': math.pi, 'left': math.pi/2, 'right': -math.pi/2}[relation]
            direction = np.array([math.cos(angle), math.sin(angle)])
        return np.r_[center+direction*distance, task['altitude_m']]

    def _flight_clear(self, name, point):
        """Surveyed footprint plus fresh peer footprints; never simulation poses."""
        point = np.asarray(point[:2], dtype=float)
        for i, key in enumerate(('x', 'y')):
            limits = self.flight_guard_bounds[key]
            if not limits[0] <= point[i] <= limits[1]:
                raise ValueError('requested flight/landing point is outside the surveyed area with rotor clearance')
        for box in self.blueprint['objects']:
            c, s = math.cos(box.get('yaw', 0.)), math.sin(box.get('yaw', 0.))
            local = (point-np.asarray(box['position'][:2])) @ np.array([[c, -s], [s, c]])
            if np.all(np.abs(local) < np.asarray(box['half_size'][:2])+.24):
                raise ValueError('requested flight/landing point lacks clearance from '+box['name'])
        for spec in self.specs:
            if spec['id'] == name: continue
            peer = self._estimate(spec['id'])
            if np.linalg.norm(point-np.asarray(peer['position_m'][:2])) < .80:
                raise ValueError('flight/landing point is too close to peer '+spec['name'])

    def _flight_route(self, name, start, goal):
        self._flight_clear(name, start); self._flight_clear(name, goal)
        dynamic = []
        for spec in self.specs:
            if spec['id'] == name: continue
            point = self._estimate(spec['id'])['position_m'][:2]
            nearest_endpoint = min(np.linalg.norm(np.asarray(p[:2])-point) for p in (start, goal))
            if nearest_endpoint < .95:
                raise ValueError('flight endpoint needs 0.95m peer clearance for tracking; requested position was not changed')
            # A requested 1m peer-relative endpoint stays exactly 1m. Keep
            # 15cm tracking margin above the .8m guard for that peer, and
            # 25cm for all other transit obstacles.
            dynamic.append({'position_m': point, 'radius_m': .95 if nearest_endpoint < 1.05 else 1.05})
        # This is a surveyed-map path. Drone observations are GNSS/attitude,
        # so there are no invented LiDAR returns in its obstacle input.
        empty_scan = {'ranges_m': [], 'angles_rad': [], 'max_range_m': 10., 'sensor_offset_body_m': [0., 0., 0.]}
        route = self.flight_planner.route(start[:2], np.asarray(goal[:2]), empty_scan,
                                           np.r_[start[:2], 0.], standoff=0., dynamic_obstacles=dynamic)
        route = [list(start[:2]), *route[1:], list(goal[:2])]
        def segment_clear(a, b):
            return self._flight_segment_clear(a, b, dynamic)
        compressed, index = [], 0
        while index < len(route)-1:
            last = index+1
            if not segment_clear(route[index], route[last]): raise ValueError('no measured-peer-clear flight route')
            for end in range(last+1, len(route)):
                if segment_clear(route[index], route[end]): last = end
            compressed.append([*route[last], float(goal[2])]); index = last
        return compressed

    def _flight_segment_clear(self, a, b, obstacles):
        """Exact swept line tests retain planning margins after compression."""
        a, b = np.asarray(a[:2], dtype=float), np.asarray(b[:2], dtype=float)
        for i, key in enumerate(('x', 'y')):
            lo, hi = self.flight_planner.blueprint['bounds'][key]
            if min(a[i], b[i]) < lo or max(a[i], b[i]) > hi: return False
        delta = b-a; length2 = float(delta@delta)
        for obstacle in obstacles:
            center = np.asarray(obstacle['position_m'])
            fraction = float(np.clip((center-a)@delta/max(length2, 1e-12), 0., 1.))
            if np.linalg.norm(a+fraction*delta-center) < obstacle['radius_m']: return False
        for box in self.blueprint['objects']:
            c, s = math.cos(box.get('yaw', 0.)), math.sin(box.get('yaw', 0.))
            rotation = np.array([[c, -s], [s, c]])
            local = (a-np.asarray(box['position'][:2]))@rotation
            direction = delta@rotation; half = np.asarray(box['half_size'][:2])+self.flight_planner.clearance
            enter, leave = 0., 1.
            for axis in range(2):
                if abs(direction[axis]) < 1e-12:
                    if abs(local[axis]) > half[axis]: enter, leave = 1., 0.; break
                else:
                    first, last = sorted(((-half[axis]-local[axis])/direction[axis], (half[axis]-local[axis])/direction[axis]))
                    enter, leave = max(enter, first), min(leave, last)
                    if enter > leave: break
            if enter <= leave: return False
        return True

    def _fly_to(self, client, task, goal):
        with self.lock:
            start = self._estimate(task['robot_id'])['position_m']
            route = self._flight_route(task['robot_id'], start, goal)
            task['flight_route_m'] = copy.deepcopy(route)
        for point in route:
            with self.lock: self._flight_clear(task['robot_id'], point)
            client.goto(point)

    def _flight_guard(self, task):
        name = task['robot_id']
        self._flight_clear(name, self._estimate(name)['position_m'])
        if task['action'] == 'approach_peer' and 'peer_reference' in task:
            peer = self._estimate(task['target']['peer']); reference = task['peer_reference']
            if (np.linalg.norm(np.asarray(peer['position_m'][:2])-reference['position_m'][:2]) > .2
                    or abs(wrap(peer['yaw']-reference['yaw'])) > .2):
                raise ValueError('peer moved; relative flight cancelled instead of chasing a changing landing point')

    def fly(self, identity):
        with self.lock:
            task = self.tasks[identity]; name = task['robot_id']; world = self.world
            system_id, port = world.drones[name].system_id, world.mavlink.address[1]
        def pose():
            with self.lock: return np.asarray(self._estimate(name)['position_m']).copy()
        def authority():
            with self.lock:
                self._authority(task)
                if task['action'] not in ('hold', 'land'): self._flight_guard(task)
        def admit(send, cleanup):
            with self.lock:
                if self.world is not world: raise Cancelled('scene changed')
                if not cleanup:
                    self._authority(task)
                    if task['action'] not in ('hold', 'land'): self._flight_guard(task)
                send()
        def phase(value):
            with self.lock: task['phase'] = value
        client = DroneClient(port, system_id, pose, authority, admit)
        with self.lock: self.clients[identity] = client
        try:
            authority()
            while True:
                with self.lock:
                    waiting = self._waiting(task)
                    if waiting: task['phase'] = 'waiting for ground formation members'
                if not waiting: break
                client.wait(.05)
            if task['action'] == 'hold':
                if pose()[2] >= .1: raise ValueError('hold requires a landed drone; use the bounded takeoff action to hover')
                phase('holding on the ground'); client.wait(task['duration_s'])
                client.land()  # Explicitly release this sender without taking off.
            elif task['action'] == 'land':
                phase('landing'); client.land()
            else:
                with self.lock:
                    task['launch_position_m'] = pose().tolist()
                    if task['action'] == 'approach_peer':
                        task['peer_reference'] = copy.deepcopy(self._estimate(task['target']['peer']))
                        task['target_position_m'] = self._peer_goal(task, pose()).tolist()
                        self._flight_route(name, pose(), task['target_position_m'])
                    elif task['action'] == 'form_triangle':
                        task['target_position_m'] = [*task['formation_goal_m'], task['altitude_m']]
                        self._flight_route(name, pose(), task['target_position_m'])
                    elif task['action'] == 'navigate':
                        task['target_position_m'] = self._flight_goal(name, task['target']['landmark'], pose(), task['altitude_m']).tolist()
                phase('taking off over MAVLink')
                home = client.takeoff(task['altitude_m'])
                if task['action'] == 'navigate':
                    phase('visiting measured landmark approach')
                    self._fly_to(client, task, task['target_position_m'])
                elif task['action'] in ('approach_peer', 'form_triangle'):
                    phase('approaching measured peer-relative point' if task['action'] == 'approach_peer' else 'approaching assigned triangle point')
                    self._fly_to(client, task, task['target_position_m'])
                if 'target_position_m' in task:
                    with self.lock:
                        observation = self._estimate(name)
                        error = float(np.linalg.norm(np.asarray(observation['position_m'])-task['target_position_m']))
                        if error > .25: raise ValueError('measured visit is outside the 0.25m target tolerance')
                        task['visit_receipt'] = {'target': copy.deepcopy(task.get('target', {'formation': 'triangle'})),
                            'target_position_m': list(task['target_position_m']), 'measured_position_m': list(observation['position_m']),
                            'position_error_m': error, 'tolerance_m': .25, 'simulation_ns': observation['simulation_ns'],
                            'host_unix_ns': observation.get('host_unix_ns'), 'source': observation.get('source')}
                phase('bounded hover'); client.wait(task['duration_s'])
                if not task.get('land_at_target'):
                    phase('returning to measured launch'); self._fly_to(client, task, [home[0], home[1], task['altitude_m']])
                else:
                    with self.lock:
                        self._flight_guard(task)
                        self._flight_clear(name, task['target_position_m'])
                phase('landing'); client.land()
            with self.lock:
                self._authority(task)
                result = {'landed': True, 'transport': 'MAVLink 2 UDP', 'commanded_travel_m': getattr(client, 'commanded_travel_m', 0.)}
                if 'visit_receipt' in task: result['visit'] = copy.deepcopy(task['visit_receipt'])
                if task.get('land_at_target'):
                    goal = self._peer_goal(task, pose()) if task['action'] == 'approach_peer' else np.asarray(task['target_position_m'])
                    error = float(np.linalg.norm(pose()[:2]-goal[:2]))
                    if error > .25: raise ValueError('landed, but measured relative placement exceeds 0.25m tolerance')
                    result.update(relative_placement_error_m=error, placement_tolerance_m=.25)
                    if task['action'] == 'approach_peer': result['peer_id'] = task['target']['peer']
                    else: result.update(self._formation_receipt(task))
                self._finish(task, phase='landed', result=result)
        except Exception as error:
            with self.lock:
                world.revoke_flight(name, client.sender)
                self._finish(task, 'cancelled' if isinstance(error, Cancelled) else 'failed', phase='landing cleanup', error=str(error))
                if client.ownership_requested and not client.released: self.cleanup.add(name)
            if client.ownership_requested and not client.released:
                try:
                    client.land()
                    with self.lock: task['phase'] = 'landed after stop or fault'
                except Exception as cleanup_error:
                    with self.lock: task['error'] += '; '+str(cleanup_error)
        finally:
            client.close()
            with self.lock:
                self.clients.pop(identity, None)
                if client.released or not client.ownership_requested: self.cleanup.discard(name)
                receipt = self.tasks.get(task.get('landing_receipt'))
                if receipt and receipt['state'] == 'running':
                    if receipt['generation'] != self.generation:
                        self._finish(receipt, 'cancelled', phase='stopped', error='operator Stop revoked authority')
                    elif client.released:
                        try:
                            self._authority(receipt)
                            self._finish(receipt, phase='landed', result={'landed': True, 'transport': 'MAVLink 2 UDP'})
                        except Exception as error:
                            self._finish(receipt, 'failed', phase='landed after deadline', error=str(error), result={'landed': True})
                    else:
                        self._finish(receipt, 'failed', phase='landing not confirmed', error=task.get('error', 'landing not confirmed'))

    def sensors(self):
        localizers, revision, last = {}, None, -1.
        while not self.quit.is_set():
            try:
                with self.lock:
                    current = self.scene_revision
                    if current != revision:
                        revision, last = current, -1.
                        localizers = {v['id']: BlueprintLocalizer(self.blueprint) for v in self.specs if v['kind'] == 'go2'}
                    if self.world.data.time-last < .15:
                        scans = None
                    else:
                        last = float(self.world.data.time)
                        scans = {name: self.world.lidar_capture(name) for name in localizers}
                        drones = {name: self.world.drone_estimate(name) for name in self.world.drones}
                if scans is None:
                    self.quit.wait(.005); continue
                estimates = {}
                for name, scan in scans.items():
                    fitted = localizers[name].estimate(scan)
                    estimates[name] = {'available': fitted['trusted'], 'reason': fitted['reason'],
                        'position_m': [*fitted['pose'][:2], scan['body_height_m']] if fitted['trusted'] else None,
                        'yaw': fitted['pose'][2] if fitted['trusted'] else None, 'confidence': fitted['confidence'],
                        'confidence_meaning': 'fit quality; not calibrated probability', 'covariance': fitted['covariance'],
                        'source': fitted['method'], 'simulation_ns': scan['simulation_ns'], 'host_monotonic_ns': scan['host_monotonic_ns'],
                        'host_unix_ns': scan['host_unix_ns'], 'epoch': scan['epoch']}
                estimates.update(drones)
                for estimate in estimates.values(): estimate['scene_revision'] = revision
                with self.lock:
                    if self.scene_revision == revision:
                        self.estimates, self.scans = estimates, scans
            except Exception as error:
                with self.lock: self.error = 'sensor acquisition: '+str(error); self.stop()
            self.quit.wait(.005)

    def run(self):
        clock, sim_clock, revision = time.monotonic(), 0., self.scene_revision
        while not self.quit.is_set():
            with self.lock:
                if revision != self.scene_revision:
                    revision, clock, sim_clock = self.scene_revision, time.monotonic(), float(self.world.data.time)
                due = sim_clock+time.monotonic()-clock
                try:
                    steps = 0
                    while self.world.data.time < due and steps < 25:
                        if self.world._steps % 25 == 0: self.control()
                        self.world.step(); steps += 1
                    if due-self.world.data.time > .25: clock, sim_clock = time.monotonic(), float(self.world.data.time)
                except Exception as error:
                    self.error = 'physics: '+str(error); self.stop()
            self.quit.wait(.001)
