"""Local motion gates and sensor-only physics; transport signatures tested in Go."""
import copy
from datetime import datetime, timezone
from http.client import HTTPConnection
from http.server import ThreadingHTTPServer
import math
import json
from pathlib import Path
import sys
import secrets
import threading
import time
from types import SimpleNamespace

import numpy as np
import pytest

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from air_ground.localization import BlueprintLocalizer, wrap
from peer_awareness.peers import PeerStore, Unavailable, unix_ns
from peer_awareness.physics import World
from peer_awareness.runtime import Runtime
from peer_awareness.server import Handler


def deadline(ns):
    seconds, fraction = divmod(ns, 1_000_000_000)
    return datetime.fromtimestamp(seconds, timezone.utc).strftime('%Y-%m-%dT%H:%M:%S')+f'.{fraction:09d}Z'


def pair_fixture(runtime):
    """Trusted-adapter unit fixture, not a WendyNet authentication claim."""
    positions = {}
    for name in ('scout', 'inspector'):
        value = runtime.sensor_state['poses'][name]
        covariance = np.eye(6)*.0001
        covariance[np.ix_([0, 1, 5], [0, 1, 5])] = value['covariance']
        x, y, yaw = value['pose']
        captured = runtime.sensor_state['stamp']['host_unix_ns']
        observation = {'kind': 'pose', 'robot_id': name, 'run_id': runtime.run_id,
            'simulation_epoch': runtime.world.epoch, 'simulation_ns': value['simulation_ns'],
            'simulation_anchor_unix_ns': runtime.anchor_unix_ns, 'captured_unix_ns': captured,
            'frame': runtime.frame, 'blueprint_sha256': runtime.blueprint['id'],
            'axes': 'ENU: x east, y north, z up', 'position_m': [x, y, .3],
            'quaternion_wxyz': [math.cos(yaw/2), 0., 0., math.sin(yaw/2)],
            'covariance': covariance.ravel().tolist()}
        digest = str((value['simulation_ns']//150_000_000)%10)*64
        positions[name] = {'robot_id': name, 'observation': observation,
            'source': {'device': name, 'app': 'localizer', 'service': 'localizer', 'stream': 'pose'},
            'version': {'epoch': 1, 'sequence': value['simulation_ns']+1},
            'envelope_sha256': digest, 'record_sha256': digest,
            'sample_valid_until': deadline(runtime.anchor_unix_ns+value['simulation_ns']+5_000_000_000),
            'physical_valid_until': deadline(captured+5_000_000_000)}
    return {'requester': positions['scout'], 'helper': positions['inspector']}


def capture(runtime, solvers):
    scans = {name: runtime.world.lidar_capture(name) for name in solvers}
    stamp = {'epoch': runtime.world.epoch, 'simulation_ns': round(runtime.world.data.time*1e9),
             'host_unix_ns': time.time_ns(), 'host_monotonic_ns': time.monotonic_ns(), 'capture_id': 'test'}
    for scan in scans.values():
        scan.update(stamp)
    poses = {name: solvers[name].estimate(scan) for name, scan in scans.items()}
    runtime.sensor_scans = scans
    runtime.sensor_state = {'ready': all(v['trusted'] for v in poses.values()), 'poses': poses,
                            'stamp': stamp, 'observations': {}, 'error': None}
    return poses


@pytest.fixture(scope='module')
def sensor_runtime():
    runtime = Runtime(World())
    solvers = {name: BlueprintLocalizer(runtime.blueprint) for name in runtime.world.robots}
    assert all(v['trusted'] for v in capture(runtime, solvers).values())
    return runtime


def test_both_robots_localize_without_truth_pose_input(sensor_runtime):
    runtime = sensor_runtime
    for name, value in runtime.sensor_state['poses'].items():
        scan = runtime.sensor_scans[name]
        assert not {'position', 'pose', 'target', 'seed'} & scan.keys()
        expected = runtime.world.starts[name]
        assert np.linalg.norm(np.array(value['pose'][:2])-expected[:2]) < .08
        assert abs(wrap(value['pose'][2]-expected[2])) < .035
    assert 'target' not in runtime.world.scene()
    assert len(runtime.world.model.actuator_trnid) == 24  # Two 12-joint Go2s, no gripper.


def store_fixture(runtime):
    state = copy.deepcopy(runtime.sensor_state)
    state['stamp']['host_unix_ns'] = time.time_ns()
    temporary = SimpleNamespace(sensor_state=state, run_id=runtime.run_id, world=runtime.world,
                                anchor_unix_ns=runtime.anchor_unix_ns, frame=runtime.frame, blueprint=runtime.blueprint)
    pair = pair_fixture(temporary)
    store = PeerStore(run_id=runtime.run_id, epoch=runtime.world.epoch, anchor_unix_ns=runtime.anchor_unix_ns,
                      frame=runtime.frame, blueprint_id=runtime.blueprint['id'], robots=['scout', 'inspector'])
    return store, pair, state['stamp']['host_unix_ns']


def test_peer_relay_does_not_refresh_original_acquisition(sensor_runtime):
    store, pair, now = store_fixture(sensor_runtime)
    store.put(pair, 0, now)
    store.put(pair, 800_000_000, now+800_000_000)
    with pytest.raises(ValueError, match='stale'):
        store.get('scout', 'inspector', 900_000_001, now+900_000_001)
    with pytest.raises(ValueError, match='stale'):
        store.get('scout', 'inspector', 0, now+1_500_000_001)


@pytest.mark.parametrize('change', ['frame', 'epoch', 'run', 'uncertain', 'indefinite', 'future', 'expiry', 'replay'])
def test_peer_invalid_metadata_is_rejected(sensor_runtime, change):
    store, pair, now = store_fixture(sensor_runtime)
    store.put(pair, 0, now)
    item = pair['requester']; value = item['observation']
    if change == 'frame': value['frame'] = {'id': 'elsewhere', 'revision': sensor_runtime.blueprint['id']}
    if change == 'epoch': value['simulation_epoch'] += 1
    if change == 'run': value['run_id'] = 'another-run'
    if change == 'uncertain': value['covariance'][0] = 4.
    if change == 'indefinite': value['covariance'][1] = value['covariance'][6] = 1.
    if change == 'future': value['simulation_ns'] = 1
    if change == 'expiry': item['physical_valid_until'] = deadline(now)
    if change == 'replay': item['envelope_sha256'] = 'a'*64
    with pytest.raises(ValueError):
        store.put(pair, 0, now)


def test_nanosecond_deadline_preserved():
    value = 1_800_000_000_987_654_321
    assert unix_ns(deadline(value)) == value


def control_fixture(sensor_runtime):
    runtime = Runtime.__new__(Runtime)
    runtime.__dict__.update(sensor_runtime.__dict__)
    runtime.tasks, runtime.requests, runtime.active = {}, {}, {}
    calls = []
    runtime.world = SimpleNamespace(epoch=sensor_runtime.world.epoch, data=SimpleNamespace(time=0.),
        robots={'scout': None, 'inspector': None}, command=lambda *v: calls.append(v), stop=lambda *v: calls.append(('stop', *v)))
    runtime.peers = PeerStore(run_id=runtime.run_id, epoch=runtime.world.epoch,
        anchor_unix_ns=runtime.anchor_unix_ns, frame=runtime.frame, blueprint_id=runtime.blueprint['id'],
        robots=runtime.world.robots)
    runtime.peer_receipts = {}
    # This fake world deliberately has no snapshot, qpos, starts, or body access.
    runtime.sensor_scans = copy.deepcopy(sensor_runtime.sensor_scans)
    runtime.sensor_state = copy.deepcopy(sensor_runtime.sensor_state)
    for scan in runtime.sensor_scans.values(): scan['host_monotonic_ns'] = time.monotonic_ns()
    runtime.sensor_state['stamp']['host_unix_ns'] = time.time_ns()
    runtime.start_mission()
    runtime.receive_pair({'task_generation': runtime.generation, 'pair': pair_fixture(runtime)})
    task = runtime.submit('inspector', {'action': 'approach_peer', 'peer': 'scout', 'generation': runtime.generation, 'request_id': 'test'})
    calls.clear()
    return runtime, task, calls


def test_control_has_no_truth_interface_and_stop_revokes(sensor_runtime):
    runtime, task, calls = control_fixture(sensor_runtime)
    runtime.control()
    assert runtime.tasks[task['task_id']]['state'] == 'running'
    assert any(v[0] == 'inspector' for v in calls)
    old = runtime.generation
    runtime.stop()
    assert runtime.tasks[task['task_id']]['state'] == 'cancelled'
    with pytest.raises(PermissionError):
        runtime.receive_pair({'task_generation': old, 'pair': pair_fixture(runtime)})


def test_approach_goal_follows_received_peer_not_fixture_start(sensor_runtime):
    runtime, task, _ = control_fixture(sensor_runtime)
    pair = runtime.peers.pairs[('scout', 'inspector')]
    pair['requester']['observation']['position_m'] = [-1.4, -.7, .3]
    runtime.control()
    assert runtime.tasks[task['task_id']]['target_estimate_m'] == [-1.4, -.7]


def test_journal_snapshot_bounds_history_and_preserves_original_peer_provenance(sensor_runtime):
    runtime, _, _ = control_fixture(sensor_runtime)
    runtime.tasks = {str(i): {'state': 'succeeded', 'ordinal': i} for i in range(50)}
    packet = runtime.peers.pairs[('scout', 'inspector')]['requester']
    packet['envelope_json'] = 'large signed proof is retained by World'
    original = packet['observation']['captured_unix_ns']
    journal = runtime.journal_state()
    assert [v['ordinal'] for v in journal['tasks']] == list(range(45, 50))
    saved = journal['received_peers'][0]['requester']
    assert saved['observation']['captured_unix_ns'] == original
    assert saved['envelope_sha256'] == packet['envelope_sha256']
    assert saved['physical_valid_until'] == packet['physical_valid_until']
    assert 'envelope_json' not in saved
    packet['observation']['captured_unix_ns'] += 1
    assert saved['observation']['captured_unix_ns'] == original


@pytest.mark.parametrize('fault', ['stale_local', 'stale_bridge', 'stale_peer', 'missing_peer', 'frame', 'uncertainty', 'future', 'posture', 'unlocalized_posture', 'replay'])
def test_active_approach_stops_when_evidence_is_lost(sensor_runtime, fault):
    runtime, task, calls = control_fixture(sensor_runtime)
    packet = runtime.peers.pairs[('scout', 'inspector')]['requester']['observation']
    if fault == 'stale_local': runtime.sensor_scans['inspector']['host_monotonic_ns'] -= 2_000_000_000
    if fault == 'stale_bridge': runtime.peer_receipts[('scout', 'inspector')] -= 1_000_000_000
    if fault == 'stale_peer': packet['captured_unix_ns'] -= 2_000_000_000
    if fault == 'missing_peer': runtime.peers.clear()
    if fault == 'frame': packet['frame'] = {'id': 'elsewhere', 'revision': runtime.blueprint['id']}
    if fault == 'uncertainty': packet['covariance'][0] = 4.
    if fault == 'future': packet['simulation_ns'] += 1
    if fault == 'posture': runtime.sensor_scans['inspector']['body_height_m'] = .1
    if fault == 'unlocalized_posture':
        runtime.sensor_scans['inspector']['body_height_m'] = .1
        runtime.sensor_state['poses']['inspector']['trusted'] = False
    if fault == 'replay': runtime.peers.pairs[('scout', 'inspector')]['requester']['envelope_sha256'] = 'f'*64
    runtime.control()
    current = runtime.tasks[task['task_id']]
    if fault.startswith('stale') or fault == 'missing_peer':
        assert current['state'] == 'running' and current['phase'] == 'holding for fresh evidence'
    else:
        assert current['state'] == 'failed'
    assert ('stop', 'inspector') in calls
    assert not any(v[0] == 'inspector' for v in calls)


def refresh_fixture(runtime, simulation_s):
    runtime.world.data.time = simulation_s
    stamp = round(simulation_s*1e9)
    runtime.sensor_state['stamp']['host_unix_ns'] = time.time_ns()
    for name in ('scout', 'inspector'):
        runtime.sensor_state['poses'][name]['simulation_ns'] = stamp
        runtime.sensor_scans[name]['host_monotonic_ns'] = time.monotonic_ns()
    runtime.receive_pair({'task_generation': runtime.generation, 'pair': pair_fixture(runtime)})


def test_stopped_hold_resumes_only_fresh_evidence_without_renewing_budgets(sensor_runtime):
    runtime, task, calls = control_fixture(sensor_runtime)
    current = runtime.tasks[task['task_id']]
    runtime.peer_receipts[('scout', 'inspector')] -= 1_000_000_000
    runtime.control()
    assert current['phase'] == 'holding for fresh evidence'
    assert ('stop', 'inspector') in calls and not any(v[0] == 'inspector' for v in calls)
    original = {key: current[key] for key in ('started', 'started_simulation_ns', 'timeout', 'max_travel_m', 'generation')}
    calls.clear()
    refresh_fixture(runtime, .5)
    runtime.control()
    assert current['state'] == 'running' and current['phase'] == 'approaching'
    assert 'hold_started_monotonic' not in current
    assert any(v[0] == 'inspector' and v[1] > 0 for v in calls)
    assert current['last_control_sim_s'] == .5 and current['commanded_travel_m'] == 0.
    assert all(current[key] == value for key, value in original.items())


@pytest.mark.parametrize('clock', ['simulation', 'physical'])
def test_hold_timeout_cannot_be_revived_by_fresh_packet(sensor_runtime, clock):
    runtime, task, calls = control_fixture(sensor_runtime)
    current = runtime.tasks[task['task_id']]
    runtime.peer_receipts[('scout', 'inspector')] -= 1_000_000_000
    runtime.control()
    calls.clear()
    refresh_fixture(runtime, 3. if clock == 'simulation' else .5)
    if clock == 'physical': current['hold_started_monotonic'] -= 3.
    runtime.control()
    assert current['state'] == 'failed' and current['error'] == 'fresh evidence hold budget exhausted'
    assert calls[-1] == ('stop', 'inspector')
    assert not any(v[0] == 'inspector' for v in calls)


def test_original_task_expiry_and_stop_still_revoke_hold(sensor_runtime):
    runtime, task, calls = control_fixture(sensor_runtime)
    current = runtime.tasks[task['task_id']]
    current['timeout'] = 1.
    runtime.peer_receipts[('scout', 'inspector')] -= 1_000_000_000
    runtime.control()
    refresh_fixture(runtime, 1.)
    runtime.control()
    assert current['state'] == 'failed' and current['error'] == 'approach time budget exhausted'
    runtime, task, calls = control_fixture(sensor_runtime)
    runtime.peer_receipts[('scout', 'inspector')] -= 1_000_000_000
    runtime.control()
    previous_generation = runtime.generation
    runtime.stop()
    calls.clear()
    with pytest.raises(PermissionError):
        runtime.receive_pair({'task_generation': previous_generation, 'pair': pair_fixture(runtime)})
    runtime.control()
    assert not calls and runtime.tasks[task['task_id']]['state'] == 'cancelled'


def test_stale_is_typed_but_future_and_bad_covariance_are_hard_failures(sensor_runtime):
    store, pair, now = store_fixture(sensor_runtime)
    with pytest.raises(Unavailable): store.put(pair, 1_000_000_000, now)
    pair['requester']['observation']['covariance'][0] = 4.
    with pytest.raises(ValueError) as error: store.put(pair, 1_000_000_000, now)
    assert not isinstance(error.value, Unavailable)
    store, pair, now = store_fixture(sensor_runtime)
    pair['requester']['observation']['simulation_ns'] = 1
    with pytest.raises(ValueError) as error: store.put(pair, 0, now)
    assert not isinstance(error.value, Unavailable)


def test_http_mutations_require_bearer_and_local_origin():
    calls = []
    server = ThreadingHTTPServer(('127.0.0.1', 0), Handler)
    server.bridge_token = secrets.token_urlsafe(36)
    server.runtime = SimpleNamespace(start_mission=lambda: calls.append('start') or {'generation': 'new'})
    def reject_pair(payload):
        if payload['fixture'] == 'unavailable':
            raise Unavailable('peer pose is stale')
        raise ValueError('peer pose is future dated')
    server.runtime.receive_pair = reject_pair
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        for headers, expected in [({}, 403),
            ({'Authorization': 'Bearer wrong'}, 403),
            ({'Authorization': 'Bearer '+server.bridge_token, 'Origin': 'http://example.test'}, 403),
            ({'Authorization': 'Bearer '+server.bridge_token}, 200)]:
            connection = HTTPConnection('127.0.0.1', server.server_port, timeout=2)
            connection.request('POST', '/api/start', '{}', headers)
            response = connection.getresponse()
            assert response.status == expected
            response.read(); connection.close()
        assert calls == ['start']
        for fixture, status in [('unavailable', 409), ('invalid', 400)]:
            connection = HTTPConnection('127.0.0.1', server.server_port, timeout=2)
            connection.request('POST', '/api/peers', json.dumps({'fixture': fixture}),
                               {'Authorization': 'Bearer '+server.bridge_token})
            response = connection.getresponse()
            assert response.status == status
            value = json.loads(response.read())
            assert value.get('code') == ('peer_position_unavailable' if status == 409 else None)
            connection.close()
    finally:
        server.shutdown(); server.server_close(); thread.join(2)


def test_headless_physics_approaches_received_estimate():
    runtime = Runtime(World(seed=101))
    solvers = {name: BlueprintLocalizer(runtime.blueprint) for name in runtime.world.robots}
    capture(runtime, solvers)
    runtime.start_mission()
    runtime.receive_pair({'task_generation': runtime.generation, 'pair': pair_fixture(runtime)})
    task = runtime.submit('inspector', {'action': 'approach_peer', 'peer': 'scout', 'generation': runtime.generation,
        'request_id': 'physics', 'timeout': 90., 'max_travel_m': 8.})
    initial = runtime.world.snapshot()['robots']['inspector']['position']
    next_scan = .15
    for step in range(25000):
        if runtime.world.data.time >= next_scan:
            capture(runtime, solvers)
            if runtime.sensor_ready():
                runtime.receive_pair({'task_generation': runtime.generation, 'pair': pair_fixture(runtime)})
            next_scan += .15
        if step % 25 == 0:
            runtime.control()
        runtime.world.step()
        if not runtime.active:
            break
    result = runtime.tasks[task['task_id']]
    assert result['state'] == 'succeeded', (result['state'], result.get('error'), runtime.world.data.time,
        result.get('distance_m'), result['traveled_m'], result['commanded_travel_m'])
    assert result['result']['arrived'] and not result['result']['help_completed']
    assert not result['result']['item_transferred']
    final = runtime.world.snapshot()['robots']['inspector']
    assert np.linalg.norm(np.asarray(final['position'])-initial) > 2.
    assert final['mode'] != 'fallen'
    assert np.max(np.abs(final['joint_torque'])) > .1
