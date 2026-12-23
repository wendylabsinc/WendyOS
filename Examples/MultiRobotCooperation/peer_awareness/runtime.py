"""Local sensor navigation toward a peer pose received through the Go bridge."""
from __future__ import annotations

import copy
import math
import threading
import time
import uuid

import numpy as np

from air_ground.localization import BlueprintLocalizer, wrap
from air_ground.planning import GroundPlanner
from ground.server import Runtime as GroundRuntime
from recording import Recorder
from .peers import MAX_SAMPLE_AGE_NS, MAX_PHYSICAL_AGE_NS, PeerStore, Unavailable, check_uncertainty, matrix, packet_digest
from .physics import CAPABILITIES, World

MAX_HOLD_SECONDS = 3.


class Runtime(GroundRuntime):
    def __init__(self, world=None, *, record_dir=None, frame_id='courtyard'):
        super().__init__(world or World())
        self.blueprint = self.world.blueprint()
        self.frame = {'id': frame_id, 'revision': self.blueprint['id']}
        self.recorder = Recorder(record_dir) if record_dir else None
        self.run_id = self.recorder.state['run_id'] if self.recorder else uuid.uuid4().hex
        self.sensor_sequence = 0
        self.sensor_thread = None
        self.sensor_scans = {}
        self.planner = GroundPlanner(self.blueprint, clearance=.43)
        self._reset_scope()

    def _reset_scope(self):
        self.anchor_unix_ns = time.time_ns()-round(self.world.data.time*1e9)
        self.peers = PeerStore(run_id=self.run_id, epoch=self.world.epoch,
                               anchor_unix_ns=self.anchor_unix_ns, frame=self.frame,
                               blueprint_id=self.blueprint['id'], robots=self.world.robots)
        self.peer_receipts = {}
        self.sensor_scans = {}
        self.sensor_state = {'ready': False, 'poses': {}, 'observations': {}, 'error': None,
                             'epoch': self.world.epoch, 'run_id': self.run_id,
                             'simulation_anchor_unix_ns': self.anchor_unix_ns}

    def start_mission(self):
        with self.lock:
            value = super().start_mission()
            value.update(run_id=self.run_id, epoch=self.world.epoch)
            return value

    def stop(self):
        with self.lock:
            result = super().stop()
            if hasattr(self, 'peers'):
                self.peers.clear()
                self.peer_receipts.clear()
            return result

    def reset(self):
        with self.lock:
            result = super().reset()
            self._reset_scope()
            return result

    def record(self, kind, value, stamp):
        if self.recorder:
            return self.recorder.record(kind, value, int(stamp['simulation_ns']), int(stamp['epoch']))
        return f"volatile/{stamp['epoch']}/{stamp['simulation_ns']}/{kind}"

    def start_sensors(self):
        self.sensor_thread = threading.Thread(target=self.sensor_loop, daemon=True)
        self.sensor_thread.start()

    def journal_state(self):
        # Called under the physics lock, copied here, committed outside it.
        # Retain exact original proof digests, source stamps and deadlines;
        # envelope bytes remain in the authenticated World/bridge evidence.
        fields = ('robot_id', 'source', 'observation', 'version', 'record_sha256',
                  'envelope_sha256', 'sample_valid_until', 'physical_valid_until', 'timing_error_bound_ns')
        pairs = [{role: {key: copy.deepcopy(pair[role][key]) for key in fields if key in pair[role]}
                  for role in ('requester', 'helper')} for pair in self.peers.pairs.values()]
        return {'generation': self.generation, 'tasks': copy.deepcopy(list(self.tasks.values())[-5:]),
                'received_peers': pairs, 'scope': {'run_id': self.run_id, 'epoch': self.world.epoch,
                    'frame': self.frame, 'blueprint_sha256': self.blueprint['id']}}

    def sensor_loop(self):
        localizers = {name: BlueprintLocalizer(self.blueprint) for name in self.world.robots}
        last, manifest, last_task_digest = None, False, None
        try:
            while not self.quit.is_set():
                with self.lock:
                    current = self.world.epoch, round(self.world.data.time*1e9)
                    if last and current[0] == last[0] and current[1]-last[1] < 150_000_000:
                        scans = None
                    else:
                        self.sensor_sequence += 1
                        stamp = {'epoch': current[0], 'simulation_ns': current[1],
                                 'host_unix_ns': time.time_ns(), 'host_monotonic_ns': time.monotonic_ns(),
                                 'capture_id': f'{current[0]}/{self.sensor_sequence}'}
                        scans = {name: self.world.lidar_capture(name) for name in localizers}
                        for scan in scans.values():
                            scan.update(stamp)
                        task_state = self.journal_state()
                        last = current
                if scans is None:
                    self.quit.wait(.005)
                    continue
                if not manifest:
                    self.record('manifest', {'blueprint': self.blueprint, 'robots': list(localizers),
                                             'capabilities': CAPABILITIES, 'clock': 'simulation_ns scoped by run_id and epoch'}, stamp)
                    manifest = True
                poses = {}
                for name, scan in scans.items():
                    estimate = localizers[name].estimate(scan)
                    estimate['input_record_id'] = self.record('lidar', scan, stamp)
                    poses[name] = estimate
                self.record('pose', poses, stamp)
                task_digest = packet_digest(task_state)
                if task_digest != last_task_digest:
                    self.record('task', task_state, stamp)
                    last_task_digest = task_digest
                # Sensor delivery time does not replace the acquisition stamp.
                while not self.quit.is_set():
                    with self.lock:
                        if self.world.epoch != stamp['epoch']:
                            break
                        if round(self.world.data.time*1e9) >= max(v['release_simulation_ns'] for v in scans.values()):
                            self.sensor_scans = scans
                            self.sensor_state = {'ready': all(v['trusted'] for v in poses.values()),
                                'poses': poses, 'observations': {name: {'accepted': False,
                                    'reason': 'pose-only sensor capture; no inspection completion evidence', 'stamp': stamp}
                                    for name in poses}, 'error': None, 'stamp': stamp,
                                'epoch': stamp['epoch'], 'simulation_ns': stamp['simulation_ns'],
                                'run_id': self.run_id, 'simulation_anchor_unix_ns': self.anchor_unix_ns,
                                'recording': 'Wendy Data durable local journal' if self.recorder else 'disabled'}
                            break
                    self.quit.wait(.003)
        except Exception as error:
            with self.lock:
                self.sensor_state.update(ready=False, error=f'{type(error).__name__}: {error}')
                self.error = f'sensor acquisition: {error}'
                self.stop()

    def local_pose(self, name):
        state = self.sensor_state
        pose = state.get('poses', {}).get(name, {})
        scan = self.sensor_scans.get(name)
        if scan and (scan['body_height_m'] < .15 or max(abs(v) for v in scan['imu']['rpy_rad'][:2]) > .6):
            raise ValueError(f'{name} measured posture is unsafe')
        if not scan or not pose.get('trusted'):
            raise Unavailable(f'{name} has no trusted current LiDAR estimate')
        if pose.get('epoch') != self.world.epoch or pose.get('blueprint_id') != self.blueprint['id']:
            raise ValueError(f'{name} LiDAR scope mismatch')
        age = round(self.world.data.time*1e9)-pose['simulation_ns']
        host_age = time.monotonic_ns()-scan['host_monotonic_ns']
        if age < 0 or host_age < 0:
            raise ValueError(f'{name} LiDAR estimate is future dated')
        covariance = matrix(pose.get('covariance'), 3)
        check_uncertainty(covariance)
        if age > MAX_SAMPLE_AGE_NS or host_age > MAX_PHYSICAL_AGE_NS:
            raise Unavailable(f'{name} LiDAR estimate is stale')
        return pose, scan

    def sensor_ready(self):
        try:
            for name in self.world.robots:
                self.local_pose(name)
            return True
        except (ValueError, KeyError, TypeError):
            return False

    def receive_pair(self, payload):
        with self.lock:
            if not self.generation or payload.get('task_generation') != self.generation:
                raise PermissionError('operator Start generation is missing or revoked')
            result = self.peers.put(payload.get('pair'), round(self.world.data.time*1e9), time.time_ns())
            key = result['requester'], result['helper']
            self.peer_receipts[key] = time.monotonic_ns()
            return result

    def peer_pair(self, requester, helper):
        pair = self.peers.get(requester, helper, round(self.world.data.time*1e9), time.time_ns())
        receipt = self.peer_receipts.get((requester, helper))
        age = time.monotonic_ns()-receipt if receipt is not None else None
        if age is not None and age < 0:
            raise ValueError('authenticated peer bridge clock moved backwards')
        if age is None or age > MAX_SAMPLE_AGE_NS:
            raise Unavailable('authenticated peer bridge is stale')
        return pair

    def submit(self, robot, payload):
        with self.lock:
            if robot not in self.world.robots or not isinstance(payload, dict):
                raise ValueError('unknown robot or invalid task')
            if not self.generation or payload.get('generation') != self.generation:
                raise PermissionError('operator Start generation is missing or revoked')
            action = payload.get('action')
            if action == 'handoff':
                raise ValueError('gripper capability missing; Go2 cannot transfer an item')
            if action != 'approach_peer':
                raise ValueError('supported action is approach_peer')
            peer = payload.get('peer')
            if peer not in self.world.robots or peer == robot:
                raise ValueError('peer must be a different commissioned robot')
            request_id = payload.get('request_id')
            if not isinstance(request_id, str) or not 1 <= len(request_id) <= 200:
                raise ValueError('request_id is required')
            key, digest = (robot, request_id), packet_digest(payload)
            if key in self.requests:
                previous, task_id = self.requests[key]
                if previous != digest:
                    raise ValueError('request_id content changed')
                return copy.deepcopy(self.tasks[task_id])
            if self.active or len(self.tasks) >= 500:
                raise ValueError('one approach owner at a time; requester must remain stationary')
            values = {}
            for name, default, low, high in [('timeout', 90., 1., 180.), ('max_travel_m', 8., .1, 15.), ('standoff_m', 1.05, .9, 3.)]:
                value = payload.get(name, default)
                if isinstance(value, bool) or not isinstance(value, (float, int)) or not math.isfinite(value) or not low <= value <= high:
                    raise ValueError(f'{name} outside approach budget')
                values[name] = float(value)
            local, _ = self.local_pose(robot)
            self.local_pose(peer)
            self.peer_pair(peer, robot)
            identity = uuid.uuid4().hex
            task = dict(task_id=identity, robot=robot, peer=peer, action=action, state='running',
                        phase='approaching', generation=self.generation, started=time.monotonic(),
                        started_simulation_ns=round(self.world.data.time*1e9), traveled_m=0.,
                        command_time_s=0., commanded_travel_m=0., route=[], waypoint=0, next_plan=0.,
                        last_pose=copy.deepcopy(local['pose']), last_pose_stamp=local['simulation_ns'],
                        last_control_sim_s=float(self.world.data.time), **values)
            self.tasks[identity], self.requests[key], self.active[robot] = task, (digest, identity), identity
            self.world.stop(peer)
            return copy.deepcopy(task)

    def control(self):
        # Only clock, command and Stop cross the world interface here. The
        # planner sees measured scans, estimates and received peer observations.
        for robot, identity in list(self.active.items()):
            task = self.tasks[identity]
            try:
                if task['generation'] != self.generation:
                    self._finish(identity, 'cancelled', error='operator Stop revoked authority')
                    continue
                now = float(self.world.data.time)
                if (time.monotonic()-task['started'] >= task['timeout']
                        or now-task['started_simulation_ns']/1e9 >= task['timeout']):
                    raise ValueError('approach time budget exhausted')
                held = task.get('hold_started_monotonic')
                if held is not None and (time.monotonic()-held >= MAX_HOLD_SECONDS
                        or now-task['hold_started_simulation_s'] >= MAX_HOLD_SECONDS):
                    raise ValueError('fresh evidence hold budget exhausted')
                local, scan = self.local_pose(robot)
                peer = task['peer']
                pair = self.peer_pair(peer, robot)
                if held is not None:
                    task.pop('hold_started_monotonic', None)
                    task.pop('hold_started_simulation_s', None)
                    task.pop('hold_reason', None)
                    task.update(last_control_sim_s=now, route=[], next_plan=0., phase='approaching')
                received = pair['requester']['observation']
                target = np.asarray(received['position_m'][:2])
                pose = np.asarray(local['pose'])
                covariance = np.asarray(local['covariance'])
                peer_covariance = np.asarray(received['covariance']).reshape(6, 6)
                # 2*(Cself+Cpeer) bounds unknown cross-correlation. It is not a
                # calibrated probability of safety or of successful contact.
                relative_sigma = math.sqrt(float(np.linalg.eigvalsh(2*(covariance[:2, :2]+peer_covariance[:2, :2])).max()))
                standoff = task['standoff_m']+3*relative_sigma
                if local['simulation_ns'] != task['last_pose_stamp']:
                    displacement = float(np.linalg.norm(pose[:2]-np.asarray(task['last_pose'][:2])))
                    dt = (local['simulation_ns']-task['last_pose_stamp'])/1e9
                    if dt <= 0 or displacement > .8*dt+.15:
                        raise ValueError('localization discontinuity; approach stopped')
                    task['traveled_m'] += displacement
                    task['last_pose'], task['last_pose_stamp'] = pose.tolist(), local['simulation_ns']
                if task['traveled_m'] > task['max_travel_m']:
                    raise ValueError('measured travel budget exhausted')
                self.world.stop(peer)
                delta_target = target-pose[:2]
                distance = float(np.linalg.norm(delta_target))
                task.update(distance_m=distance, target_estimate_m=target.tolist(),
                            peer_version=copy.deepcopy(pair['requester']['version']),
                            peer_source=copy.deepcopy(pair['requester']['source']),
                            peer_capture_simulation_ns=received['simulation_ns'],
                            position_sigma_bound_m=relative_sigma, effective_standoff_m=standoff)
                ranges = np.asarray([np.inf if v is None else v for v in scan['ranges_m']])
                if np.min(ranges) < .3:
                    raise ValueError('measured obstacle too close for body rotation')
                if distance < standoff-.3:
                    raise ValueError('peer clearance margin exhausted')
                heading_peer = float(wrap(math.atan2(delta_target[1], delta_target[0])-pose[2]))
                if distance <= standoff+.23:
                    if abs(heading_peer) > .12:
                        self.world.command(robot, 0., 0., float(np.clip(heading_peer*1.5, -.5, .5)))
                    else:
                        self._finish(identity, 'succeeded', phase='arrived', result={
                            'arrived': True, 'help_completed': False, 'item_transferred': False,
                            'distance_m': distance, 'position_sigma_bound_m': relative_sigma,
                            'peer_record_sha256': pair['requester']['record_sha256'],
                            'peer_capture_simulation_ns': received['simulation_ns'],
                            'local_capture_simulation_ns': local['simulation_ns'],
                            'reason': 'measured peer rendezvous; no inspection or transfer confirmation'})
                    continue
                if now >= task['next_plan'] or not task['route']:
                    task['route'] = self.planner.route(pose[:2], target, scan, pose, standoff=standoff)
                    task['waypoint'], task['next_plan'] = 1, now+.45
                route = task['route']
                while task['waypoint'] < len(route)-1 and np.linalg.norm(np.asarray(route[task['waypoint']])-pose[:2]) < .35:
                    task['waypoint'] += 1
                point = route[min(task['waypoint'], len(route)-1)]
                delta = np.asarray(point)-pose[:2]
                heading = float(wrap(math.atan2(delta[1], delta[0])-pose[2]))
                front = np.abs(scan['angles_rad']) < .4
                observed = np.count_nonzero(np.isfinite(ranges[front])) >= max(5, math.ceil(np.count_nonzero(front)*.6))
                clearance = float(np.min(ranges[front]))
                vx = min(.45, max(.3, float(np.linalg.norm(delta))*.9)) if abs(heading) < .5 and observed and clearance > .65 else 0.
                task['phase'] = 'approaching' if observed and clearance > .65 else 'holding for measured clearance'
                elapsed = max(0., now-task['last_control_sim_s'])
                task['last_control_sim_s'] = now
                if vx:
                    task['command_time_s'] += elapsed
                task['commanded_travel_m'] += vx*elapsed
                if task['commanded_travel_m'] > task['max_travel_m']:
                    raise ValueError('commanded travel budget exhausted')
                self.world.command(robot, vx, 0., float(np.clip(heading*1.8, -.6, .6)))
            except Unavailable as error:
                # Missing radio/sensor evidence stops commands immediately.
                # Refresh can resume only this still-authorized task, within
                # three seconds and without renewing any original budget.
                self.world.stop(robot)
                self.world.stop(task['peer'])
                task.setdefault('hold_started_monotonic', time.monotonic())
                task.setdefault('hold_started_simulation_s', float(self.world.data.time))
                task.update(phase='holding for fresh evidence', hold_reason=str(error),
                            last_control_sim_s=float(self.world.data.time))
            except (ValueError, KeyError, TypeError) as error:
                self._finish(identity, 'failed', phase='stopped', error=str(error))

    def peer_snapshot(self):
        result = []
        for (requester, helper), pair in self.peers.pairs.items():
            try:
                self.peer_pair(requester, helper)
                fresh, reason = True, None
            except (ValueError, KeyError) as error:
                fresh, reason = False, str(error)
            result.append({'requester': requester, 'helper': helper, 'fresh': fresh,
                           'reason': reason, 'pair': copy.deepcopy(pair)})
        return result

    def snapshot(self):
        with self.lock:
            result = super().snapshot()  # Rendering/evaluation only; never used by control().
            result.update(sensor_mode=True, sensors=copy.deepcopy(self.sensor_state),
                          peers=self.peer_snapshot(), tasks=copy.deepcopy(list(self.tasks.values())[-20:]),
                          capabilities={name: CAPABILITIES for name in self.world.robots},
                          localization='Both Go2s: noisy LiDAR matched to surveyed geometry; browser bodies are evaluation truth.',
                          transport='Received estimated positions via authenticated WendyNet bridge')
            result['sensors']['ready'] = self.sensor_ready()
            return result
