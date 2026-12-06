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
from .physics import CAPABILITIES, TIMESTEP, World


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
            self.pump()
            if np.linalg.norm(self.pose()-goal) < .13 and np.linalg.norm(self.target-goal) < .02:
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
        self.estimates, self.scans = {}, {}
        self.error, self.cleanup = None, set()

    def catalog(self):
        return {'max_robots': 6, 'robots': [
            {'kind': 'go2', 'label': 'Unitree Go2', 'description': 'Pinned ONNX walking policy, joint torque physics and noisy LiDAR.', 'capabilities': CAPABILITIES['go2']},
            {'kind': 'drone', 'label': 'Crazyflie drone', 'description': 'Four physical rotors controlled through loopback MAVLink; bounded flights automatically return and land.', 'capabilities': CAPABILITIES['drone']} ]}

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
                'robots': robots, 'landmarks': [{'id': b['name'], 'label': b['name'].replace('_', ' '),
                    'position_m': b['position'], 'half_size_m': b['half_size']} for b in self.blueprint['objects']],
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
        flight_reserved = bool(self.clients) or any(robots[name]['kind'] == 'drone' for name in self.active)
        for action in plan['actions']:
            if not isinstance(action, dict) or set(action)-{'robot_id', 'action', 'target', 'altitude_m', 'duration_s'}:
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
            seen.add(name)
            item = copy.deepcopy(action)
            if verb == 'navigate':
                target = action.get('target', {})
                if set(target) != {'landmark'} or target['landmark'] not in landmarks:
                    raise ValueError('navigate requires one known landmark')
            elif verb == 'approach_peer':
                target = action.get('target', {})
                if set(target) != {'peer'} or target['peer'] not in robots or target['peer'] == name:
                    raise ValueError('approach requires a different scene peer')
                self._estimate(target['peer'])
            elif 'target' in action: raise ValueError('this action does not accept a target')
            altitude, duration = action.get('altitude_m', 1.8), action.get('duration_s', 3.)
            if any(isinstance(v, bool) or not isinstance(v, (int, float)) or not math.isfinite(v) for v in (altitude, duration)):
                raise ValueError('action bounds must be finite')
            if not 1.6 <= altitude <= 2.8 or not 1 <= duration <= 10: raise ValueError('altitude/duration exceeds bounded action limits')
            if verb != 'observe': self._estimate(name)
            item.update(kind=kind, altitude_m=float(altitude), duration_s=float(duration), timeout_s=float(timeout))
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
            return {'task_ids': identities, 'generation': generation}

    def _finish(self, task, state='succeeded', **values):
        if task['state'] == 'cancelled' or task['generation'] != self.generation:
            state = 'cancelled'
        task.update(state=state, **values)
        if self.active.get(task['robot_id']) == task['id']: self.active.pop(task['robot_id'], None)
        self.world.stop(task['robot_id'])

    def _authority(self, task):
        if task['generation'] != self.generation or task['state'] != 'running' or self.quit.is_set():
            raise Cancelled('task authority revoked')
        if task.get('land_requested'): raise Cancelled('landing requested')
        if time.monotonic()-task['started'] > task['timeout_s'] or self.world.data.time-task['started_simulation_s'] > task['timeout_s']:
            raise TimeoutError('task time budget exhausted')

    def control(self):
        for name, identity in list(self.active.items()):
            task = self.tasks[identity]
            if task['kind'] != 'go2': continue
            try:
                self._authority(task)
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
                target = (np.array(self._estimate(task['target']['peer'])['position_m'][:2]) if task['action'] == 'approach_peer'
                          else np.array(next(v['position'][:2] for v in self.blueprint['objects'] if v['name'] == task['target']['landmark'])))
                delta = target-pose[:2]; distance = float(np.linalg.norm(delta)); task['distance_m'] = distance
                standoff = 1.25 if task['action'] == 'approach_peer' else 1.05
                if distance <= standoff+.23:
                    self._finish(task, phase='arrived', result={'arrived': True, 'item_transferred': False, 'distance_m': distance}); continue
                now = float(self.world.data.time)
                if now >= task['next_plan'] or not task['route']:
                    task['route'] = self.planner.route(pose[:2], target, scan, pose, standoff=standoff, dynamic_obstacles=dynamic)
                    task['waypoint'], task['next_plan'] = 1, now+.45
                route = task['route']
                while task['waypoint'] < len(route)-1 and np.linalg.norm(np.asarray(route[task['waypoint']])-pose[:2]) < .35: task['waypoint'] += 1
                delta = np.asarray(route[min(task['waypoint'], len(route)-1)])-pose[:2]
                heading = float(wrap(math.atan2(delta[1], delta[0])-pose[2]))
                ranges = np.array([np.inf if v is None else v for v in scan['ranges_m']]); front = np.abs(scan['angles_rad']) < .4
                if ranges.min() < .3: raise ValueError('obstacle clearance exhausted')
                clear = np.count_nonzero(np.isfinite(ranges[front])) >= math.ceil(np.count_nonzero(front)*.6) and ranges[front].min() > .65
                vx = min(.45, max(.3, float(np.linalg.norm(delta))*.9)) if clear and abs(heading) < .5 else 0.
                # Other robots are dynamic obstacles, using estimates only.
                for obstacle in dynamic:
                    if np.linalg.norm(np.asarray(obstacle['position_m'])-pose[:2]) < 1.0: vx = 0.
                task['commanded_travel_m'] += vx*max(0., now-task['last_control']); task['last_control'] = now
                task['phase'] = 'approaching' if vx else 'holding or turning with measured clearance'
                self.world.command(name, vx, 0., float(np.clip(heading*1.8, -.6, .6)))
            except Exception as error:
                self._finish(task, 'cancelled' if isinstance(error, Cancelled) else 'failed', phase='stopped', error=str(error))

    def _flight_goal(self, landmark, home, altitude):
        box = next(v for v in self.blueprint['objects'] if v['name'] == landmark)
        center = np.array(box['position'][:2]); direction = np.asarray(home[:2])-center
        point = center+direction/max(np.linalg.norm(direction), 1e-9)*(float(np.linalg.norm(box['half_size'][:2]))+.9)
        point = np.clip(point, [-2.7, -1.8], [2.7, 1.8])
        return np.r_[point, altitude]

    def fly(self, identity):
        with self.lock:
            task = self.tasks[identity]; name = task['robot_id']; world = self.world
            system_id, port = world.drones[name].system_id, world.mavlink.address[1]
        def pose():
            with self.lock: return np.asarray(self._estimate(name)['position_m']).copy()
        def authority():
            with self.lock: self._authority(task)
        def admit(send, cleanup):
            with self.lock:
                if self.world is not world: raise Cancelled('scene changed')
                if not cleanup: self._authority(task)
                send()
        def phase(value):
            with self.lock: task['phase'] = value
        client = DroneClient(port, system_id, pose, authority, admit)
        with self.lock: self.clients[identity] = client
        try:
            authority()
            if task['action'] == 'hold':
                if pose()[2] >= .1: raise ValueError('hold requires a landed drone; use the bounded takeoff action to hover')
                phase('holding on the ground'); client.wait(task['duration_s'])
                client.land()  # Explicitly release this sender without taking off.
            elif task['action'] == 'land':
                phase('landing'); client.land()
            else:
                with self.lock: task['launch_position_m'] = pose().tolist()
                phase('taking off over MAVLink')
                home = client.takeoff(task['altitude_m'])
                if task['action'] == 'navigate':
                    phase('visiting measured landmark approach')
                    client.goto(self._flight_goal(task['target']['landmark'], home, task['altitude_m']))
                phase('bounded hover'); client.wait(task['duration_s'])
                phase('returning to measured launch'); client.goto([home[0], home[1], task['altitude_m']])
                phase('landing'); client.land()
            with self.lock:
                self._authority(task)
                self._finish(task, phase='landed', result={'landed': True, 'transport': 'MAVLink 2 UDP'})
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
