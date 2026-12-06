"""Editable physics, measured-peer planning and irreversible flight Stop gates."""
import copy
from pathlib import Path
import socket
import sys
import threading
import time
import numpy as np
import pytest
from pymavlink.dialects.v20 import common as mav

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from playground.physics import World
from playground.runtime import Cancelled, DroneClient, Runtime


def wait_for(predicate, timeout=5.):
    until = time.monotonic()+timeout
    while time.monotonic() < until:
        value = predicate()
        if value: return value
        time.sleep(.025)
    raise AssertionError('condition did not become true before deadline')


def ready(runtime):
    return all(v['estimate']['available'] for v in runtime.context()['robots'])


def measured(runtime):
    """Explicit admission fixture; real sensor acquisition is tested separately."""
    for spec in runtime.specs:
        runtime.estimates[spec['id']] = {'available': True, 'scene_revision': runtime.scene_revision,
            'position_m': [*spec['position'][:2], .0125 if spec['kind'] == 'drone' else .34],
            'simulation_ns': round(runtime.world.data.time*1e9), 'host_monotonic_ns': time.monotonic_ns(), 'yaw': 0.}


def action(robot_id, verb, **kw):
    return {'actions': [{'robot_id': robot_id, 'action': verb, **kw}], 'timeout_s': 45.}


def drone_specs(count=1):
    return [{'id': f'drone-{i+1}', 'name': f'Drone {i+1}', 'kind': 'drone', 'position': [float(i*2-2), -1., 0.]} for i in range(count)]


def test_scene_rebuild_is_revisioned_and_capacity_bounded():
    runtime = Runtime([])
    try:
        generation, revision = runtime.generation, runtime.scene_revision
        for i in range(6): runtime.spawn({'kind': 'drone', 'name': f'Drone {i}'})
        assert len(runtime.world.drones) == 6 and runtime.world.model.nu == 24
        assert runtime.generation != generation and runtime.scene_revision == revision+6
        assert len(set(v.system_id for v in runtime.world.drones.values())) == 6
        assert len(runtime.scene()['robot_bodies']) == 6
        with pytest.raises(ValueError, match='at most six'): runtime.spawn({'kind': 'go2', 'name': 'Seventh'})
        runtime.remove(runtime.specs[-1]['id'])
        assert len(runtime.specs) == 5
        assert runtime.reset()['scene_revision'] == revision+8
    finally: runtime.close()


def test_pinned_gaits_and_rotors_compose_without_actuator_overlap():
    specs = [*drone_specs(2), {'id': 'dog-a', 'name': 'A', 'kind': 'go2', 'position': [-2., 1., 0.]},
             {'id': 'dog-b', 'name': 'B', 'kind': 'go2', 'position': [0., 1., 0.]}]
    world = World(specs)
    try:
        indices = [int(a) for robot in world.robots.values() for a in robot.actuators]
        assert len(indices) == len(set(indices)) == 32
        for _ in range(100): world.step()
        assert np.isfinite(world.data.qpos).all()
        assert all(r.policy.period > 0 for r in world.ground_robots.values())
    finally: world.close()


def test_plan_admission_is_atomic_and_stop_revokes_generation():
    runtime = Runtime(drone_specs(2))
    try:
        measured(runtime)
        plan = {'actions': [{'robot_id': 'drone-1', 'action': 'takeoff'}, {'robot_id': 'drone-2', 'action': 'takeoff'}]}
        with pytest.raises(ValueError, match='one drone flight'): runtime.submit_plan(plan, 'prompt', runtime.generation)
        assert not runtime.active and not runtime.tasks
        generation = runtime.generation; runtime.stop()
        with pytest.raises(PermissionError, match='revoked'): runtime.submit_plan(action('drone-1', 'takeoff'), 'old', generation)
        runtime.estimates['drone-1']['host_monotonic_ns'] -= 2_000_000_000
        with pytest.raises(ValueError, match='stale'): runtime.submit_plan(action('drone-1', 'takeoff'), 'new', runtime.generation)
        assert not runtime.active
    finally: runtime.close()


def test_revoked_udp_sender_cannot_replay_queued_setpoint_or_arm():
    world = World(drone_specs()); sender = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    sender.bind(('127.0.0.1', 0)); sender.connect(world.mavlink.address)
    class Writer:
        def write(self, data): sender.send(data)
    encoder = mav.MAVLink(Writer(), srcSystem=241, srcComponent=190)
    try:
        vehicle = world.mavlink.vehicles[0]; vehicle.offboard, vehicle.last_target = True, time.monotonic()
        encoder.set_position_target_local_ned_send(1, 1, 1, mav.MAV_FRAME_LOCAL_NED, 0xDC0,
                                                  -1., -2., -1.8, 0., 0., 0., 0., 0., 0., 0., 0.)
        encoder.command_long_send(1, 1, mav.MAV_CMD_COMPONENT_ARM_DISARM, 0, 1., 0., 0., 0., 0., 0., 0.)
        world.revoke_flight('drone-1', (*sender.getsockname(), 241, 190))
        world.step()  # Both datagrams queued before Stop are processed afterwards.
        assert not vehicle.armed and vehicle.accepted_targets == 0
        assert vehicle.rejected_targets == 1
    finally: sender.close(); world.close()


def test_final_send_checks_authority_before_any_arm_packet():
    sink = socket.socket(socket.AF_INET, socket.SOCK_DGRAM); sink.bind(('127.0.0.1', 0)); sink.settimeout(.05)
    revoked = threading.Event(); lock = threading.RLock()
    def authority():
        if revoked.is_set(): raise Cancelled('revoked')
    def admit(send, cleanup):
        with lock:
            if not cleanup: authority()
            send()
    client = DroneClient(sink.getsockname()[1], 1, lambda: np.array([0., 0., .02]), authority, admit)
    try:
        with lock: revoked.set()
        with pytest.raises(Cancelled): client.command(mav.MAV_CMD_COMPONENT_ARM_DISARM, 1.)
        with pytest.raises(socket.timeout): sink.recv(8192)
        client.landing = True
        with pytest.raises(Cancelled, match='cannot restore'): client.command(mav.MAV_CMD_COMPONENT_ARM_DISARM, 1.)
    finally: client.close(); sink.close()


@pytest.mark.parametrize('landing_fails', [False, True])
def test_stop_during_landing_stays_cancelled(monkeypatch, landing_fails):
    runtime = Runtime(drone_specs()); measured(runtime)
    landing, release = threading.Event(), threading.Event()
    class Client:
        def __init__(self, *args):
            self.sender = ('127.0.0.1', 39997, 241, 190)
            self.ownership_requested, self.released = True, False
        def takeoff(self, altitude): return np.array([-2., -1., .02])
        def wait(self, duration): pass
        def goto(self, goal): pass
        def land(self):
            landing.set(); assert release.wait(3.); self.released = True
            if landing_fails: raise RuntimeError('ack failure after Stop')
        def close(self): pass
    monkeypatch.setattr('playground.runtime.DroneClient', Client)
    try:
        identity = runtime.submit_plan(action('drone-1', 'takeoff'), 'prompt', runtime.generation)['task_ids'][0]
        assert landing.wait(3.) and not runtime.state()['can_edit']
        runtime.stop(); release.set(); wait_for(lambda: not runtime.clients)
        assert runtime.task(identity)['state'] == 'cancelled' and not runtime.cleanup
    finally: release.set(); runtime.close()


def test_land_action_never_calls_takeoff(monkeypatch):
    runtime = Runtime(drone_specs()); measured(runtime); calls = []
    class Client:
        def __init__(self, *args):
            self.sender = ('127.0.0.1', 39996, 241, 190)
            self.ownership_requested, self.released = False, False
        def takeoff(self, *args): raise AssertionError('land must not take off')
        def land(self): calls.append('land'); self.released = True
        def close(self): pass
    monkeypatch.setattr('playground.runtime.DroneClient', Client)
    try:
        runtime.estimates['drone-1']['position_m'][2] = .09
        identity = runtime.submit_plan(action('drone-1', 'land'), 'prompt', runtime.generation)['task_ids'][0]
        wait_for(lambda: runtime.task(identity)['state'] != 'running')
        assert calls == ['land'] and runtime.task(identity)['state'] == 'succeeded'
    finally: runtime.close()


def test_actual_sensor_context_and_ground_hold():
    runtime = Runtime(); runtime.start()
    try:
        wait_for(lambda: ready(runtime)); context = runtime.context()
        assert 'body_positions' not in context and 'scene' not in context
        assert all('position' not in r and 'position_m' in r['estimate'] for r in context['robots'])
        with runtime.lock: scan = copy.deepcopy(runtime.scans['go2-1'])
        assert not {'pose', 'position', 'truth', 'target'} & scan.keys()
        identity = runtime.submit_plan(action('go2-1', 'hold', duration_s=1.), 'hold', runtime.generation)['task_ids'][0]
        with pytest.raises(ValueError, match='finish or stop'): runtime.spawn({'kind': 'drone', 'name': 'Too soon'})
        wait_for(lambda: runtime.task(identity)['state'] != 'running')
        assert runtime.task(identity)['state'] == 'succeeded'
    finally: runtime.close()


def test_actual_mavlink_prestream_stop_releases_sender_then_next_flight_lands():
    runtime = Runtime(drone_specs()); runtime.start()
    try:
        wait_for(lambda: ready(runtime))
        identity = runtime.submit_plan(action('drone-1', 'takeoff', duration_s=1.), 'first', runtime.generation)['task_ids'][0]
        wait_for(lambda: runtime.world.mavlink.vehicles[0].accepted_targets > 2)
        assert not runtime.world.mavlink.vehicles[0].armed
        runtime.stop(); wait_for(lambda: not runtime.clients and not runtime.cleanup)
        assert runtime.task(identity)['state'] == 'cancelled'
        assert runtime.world.mavlink.vehicles[0].owner is None
        next_id = runtime.submit_plan(action('drone-1', 'takeoff', duration_s=1.), 'second', runtime.generation)['task_ids'][0]
        wait_for(lambda: runtime.task(next_id)['state'] != 'running', timeout=35.)
        assert runtime.task(next_id)['state'] == 'succeeded', runtime.task(next_id)
        wait_for(lambda: not runtime.clients)
        assert runtime.task(next_id)['result']['landed'] and runtime.world.mavlink.vehicles[0].owner is None
        assert runtime.state()['can_edit']
    finally: runtime.close()


def test_integer_capture_clock_does_not_make_fresh_samples_future():
    runtime = Runtime(drone_specs())
    try:
        runtime.world.data.time = 2.00199999999999
        measured(runtime)
        assert runtime._estimate('drone-1')['simulation_ns'] == 2_002_000_000
        runtime.estimates['drone-1']['simulation_ns'] += 1
        with pytest.raises(ValueError, match='stale'): runtime._estimate('drone-1')
    finally: runtime.close()


def test_actual_grounded_drone_hold_and_land_via_existing_second_system_owner():
    runtime = Runtime(drone_specs(2)); runtime.start()
    try:
        wait_for(lambda: ready(runtime))
        hold = runtime.submit_plan(action('drone-2', 'hold', duration_s=1.), 'hold', runtime.generation)['task_ids'][0]
        wait_for(lambda: runtime.task(hold)['state'] != 'running')
        assert runtime.task(hold)['state'] == 'succeeded'
        assert runtime.world.mavlink.vehicles[1].accepted_targets == 0
        wait_for(lambda: not runtime.clients)
        flight = runtime.submit_plan(action('drone-2', 'takeoff', duration_s=10.), 'flight', runtime.generation)['task_ids'][0]
        wait_for(lambda: runtime.context()['robots'][1]['estimate']['position_m'][2] > .4, timeout=8.)
        with pytest.raises(ValueError, match='one drone flight'):
            runtime.submit_plan(action('drone-1', 'takeoff'), 'collision', runtime.generation)
        land = runtime.submit_plan(action('drone-2', 'land'), 'land', runtime.generation)['task_ids'][0]
        wait_for(lambda: runtime.task(land)['state'] != 'running', timeout=20.)
        assert runtime.task(land)['state'] == 'succeeded', runtime.task(land).get('error')
        assert runtime.task(flight)['state'] == 'cancelled'
        assert runtime.world.mavlink.vehicles[1].owner is None
        assert runtime.world.mavlink.vehicles[0].accepted_targets == 0
        assert runtime.state()['can_edit']
    finally: runtime.close()
