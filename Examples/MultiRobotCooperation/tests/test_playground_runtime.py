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


def test_landmark_metadata_matches_actual_colored_geometry_without_mutating_map():
    runtime = Runtime([])
    try:
        scene = runtime.scene(); context = runtime.context()
        assert scene['landmarks'] == context['landmarks'] and len(scene['landmarks']) == 5
        assert len({v['color'] for v in scene['landmarks']}) == 5
        for item, box in zip(scene['landmarks'], runtime.blueprint['objects']):
            assert item['position_m'] == box['position'] and item['half_size_m'] == box['half_size']
            assert item['yaw_rad'] == box['yaw'] and item['geom_names'] == [box['name']]
            geom = runtime.world.model.geom(box['name'])
            assert np.allclose(runtime.world.model.geom_rgba[geom.id], item['rgba'])
    finally: runtime.close()


@pytest.mark.parametrize('relation,expected', [('ahead', [-1.,1.]), ('behind', [-1.,-1.]), ('left', [-2.,0.]), ('right', [0.,0.])])
def test_relative_goal_uses_fresh_measured_heading(relation, expected):
    specs = [*drone_specs(), {'id':'scout','kind':'go2','name':'Scout','position':[-1.,0.,0.]}]
    runtime = Runtime(specs)
    try:
        measured(runtime); runtime.estimates['scout']['yaw'] = np.pi/2
        task = {'target': {'peer':'scout','relation':relation,'distance_m':1.}, 'altitude_m':1.8}
        assert np.allclose(runtime._peer_goal(task, [2.,0.,0.])[:2], expected)
        runtime.estimates['scout']['host_monotonic_ns'] -= 2_000_000_000
        with pytest.raises(ValueError, match='stale'): runtime._peer_goal(task, [2.,0.,0.])
    finally: runtime.close()


def test_relative_point_rejects_bad_clearance_and_never_changes_requested_distance():
    runtime = Runtime(); measured(runtime)
    try:
        request = action('drone-1','approach_peer',target={'peer':'go2-1','relation':'behind','distance_m':3.},land_at_target=True)
        with pytest.raises(ValueError, match='outside the surveyed'): runtime.submit_plan(request,'bad',runtime.generation)
        assert not runtime.active and not runtime.tasks and request['actions'][0]['target']['distance_m'] == 3.
        valid = action('drone-1','approach_peer',target={'peer':'go2-1','relation':'left','distance_m':1.},land_at_target=True)
        admitted = runtime._validate_plan(valid)
        assert admitted[0]['target']['distance_m'] == 1.
    finally: runtime.close()


def test_triangle_rejects_unsafe_spacing_and_assigns_complete_dependency_chain(monkeypatch):
    runtime = Runtime(); runtime.spawn({'kind':'go2','name':'Helper'}); measured(runtime)
    try:
        names = [s['id'] for s in runtime.specs]
        plan = {'actions':[{'robot_id':name,'action':'form_triangle','spacing_m':1.} for name in names]}
        with pytest.raises(ValueError, match='1.5..3'): runtime.submit_plan(plan,'small',runtime.generation)
        assert not runtime.tasks
        for item in plan['actions']: item['spacing_m'] = 1.8
        monkeypatch.setattr(runtime,'fly',lambda identity:None)
        ids = runtime.submit_plan(plan,'valid',runtime.generation)['task_ids']
        tasks = [runtime.task(identity) for identity in ids]
        assert sorted(len(t['wait_for']) for t in tasks) == [0,1,2]
        drone = next(t for t in tasks if t['kind']=='drone')
        assert drone['land_at_target'] and len(drone['wait_for']) == 2
        assert all(t['formation_ids'] == drone['formation_ids'] for t in tasks)
        runtime.stop()
        assert all(runtime.task(identity)['state']=='cancelled' for identity in ids)
    finally: runtime.cleanup.clear(); runtime.close()


def test_actual_drone_lands_one_metre_behind_fresh_measured_peer():
    runtime = Runtime([{'id':'d','name':'Drone','kind':'drone','position':[1.,-.8,0.]},
                       {'id':'s','name':'Scout','kind':'go2','position':[-.5,0.,0.]}]); runtime.start()
    try:
        wait_for(lambda:ready(runtime))
        plan = action('d','approach_peer',target={'peer':'s','relation':'behind','distance_m':1.},land_at_target=True,duration_s=1.)
        plan['timeout_s']=70.
        identity = runtime.submit_plan(plan,'behind',runtime.generation)['task_ids'][0]
        wait_for(lambda:runtime.task(identity)['state']!='running',timeout=50.)
        task = runtime.task(identity)
        assert task['state']=='succeeded', task.get('error')
        assert task['result']['landed'] and task['result']['relative_placement_error_m'] <= .25
        assert task['result']['visit']['target']['relation'] == 'behind'
        assert task['result']['visit']['position_error_m'] <= .25
        assert task['result']['visit']['simulation_ns'] < runtime._estimate('d')['simulation_ns']
        assert runtime.world.mavlink.vehicles[0].owner is None
        assert len(task['flight_route_m']) >= 2  # Detour around the peer's occupied footprint.
    finally:runtime.close()


def test_failed_waiting_formation_member_revokes_running_siblings(monkeypatch):
    runtime=Runtime(); runtime.spawn({'kind':'go2','name':'Helper'}); measured(runtime)
    monkeypatch.setattr(runtime,'fly',lambda identity:None)
    try:
        plan={'actions':[{'robot_id':s['id'],'action':'form_triangle','spacing_m':1.8} for s in runtime.specs]}
        ids=runtime.submit_plan(plan,'triangle',runtime.generation)['task_ids']
        drone=next(runtime.tasks[i] for i in ids if runtime.tasks[i]['kind']=='drone')
        with runtime.lock:
            ground=next(runtime.tasks[i] for i in ids if runtime.tasks[i]['kind']=='go2')
            runtime.world.command(ground['robot_id'],.3,0.,0.)
            runtime._finish(drone,'failed',phase='stopped',error='measured peer stale')
            assert all(runtime.tasks[i]['state']!='running' for i in ids)
            assert all(not np.any(r.command) for r in runtime.world.ground_robots.values())
            assert not runtime.active
    finally: runtime.cleanup.clear(); runtime.close()


def test_relative_flight_reserves_stationary_peers_and_detects_heading_change(monkeypatch):
    runtime=Runtime(); measured(runtime); monkeypatch.setattr(runtime,'fly',lambda identity:None)
    try:
        plan=action('drone-1','approach_peer',target={'peer':'go2-1','relation':'left','distance_m':1.})
        identity=runtime.submit_plan(plan,'relative',runtime.generation)['task_ids'][0]
        task=runtime.tasks[identity]; task['peer_reference']=copy.deepcopy(runtime.estimates['go2-1'])
        with pytest.raises(ValueError,match='stationary'):
            runtime.submit_plan(action('go2-1','navigate',target={'landmark':'north_bench'}),'move',runtime.generation)
        runtime._flight_guard(task)
        runtime.estimates['go2-1']['yaw'] += .3
        with pytest.raises(ValueError,match='peer moved'):runtime._flight_guard(task)
    finally:runtime.cleanup.clear();runtime.close()


def test_formation_controller_uses_admitted_tolerance_and_viable_gait_speed():
    runtime=Runtime([{'id':'g','kind':'go2','name':'Ground','position':[0.,0.,0.]}]); measured(runtime)
    try:
        runtime.scans['g']=runtime.world.lidar_capture('g')
        task={'id':'f','task_id':'f','robot_id':'g','kind':'go2','action':'form_triangle',
              'generation':runtime.generation,'state':'running','phase':'starting',
              'started':time.monotonic(),'started_simulation_s':runtime.world.data.time,'timeout_s':45.,
              'formation_goal_m':[.15,0.],'arrival_tolerance_m':.10,'spacing_m':1.8,
              'route':[],'next_plan':0.,'last_control':runtime.world.data.time,'traveled_m':0.,
              'commanded_travel_m':0.,'formation_ids':['f','later']}
        runtime.tasks['f']=task;runtime.active['g']='f'
        runtime.control()
        assert task['state']=='running'  # The old 20cm gate prematurely succeeded here.
        assert runtime.world.ground_robots['g'].command[0] == pytest.approx(.3)
        task['formation_goal_m']=[.09,0.]
        runtime.control()
        assert task['state']=='succeeded' and not np.any(runtime.world.ground_robots['g'].command)
    finally:runtime.close()


def test_formation_receipt_reports_tighter_bound_and_rejects_old_20cm_errors():
    runtime=Runtime(drone_specs(3)); measured(runtime)
    try:
        goals=[[0.,0.],[1.8,0.],[.9,1.8*np.sqrt(3)/2]]
        for i,spec in enumerate(runtime.specs):
            identity=str(i);runtime.estimates[spec['id']]['position_m']=[*goals[i],.02]
            runtime.tasks[identity]={'id':identity,'robot_id':spec['id'],'kind':'drone','state':'succeeded',
                'generation':runtime.generation,'formation_goal_m':goals[i],'formation_ids':['0','1','2'],
                'spacing_m':1.8,'arrival_tolerance_m':.10}
        receipt=runtime._formation_receipt(runtime.tasks['2'])
        assert receipt['position_tolerance_m']==pytest.approx(.18)
        assert receipt['spacing_tolerance_m']==pytest.approx(.30)
        runtime.estimates['drone-1']['position_m'][0]=-.201
        with pytest.raises(ValueError,match='exceeds placement tolerance'):runtime._formation_receipt(runtime.tasks['2'])
    finally:runtime.close()


def test_actual_go2_short_formation_approach_overcomes_low_speed_deadzone():
    runtime=Runtime([{'id':'g','kind':'go2','name':'Ground','position':[0.,0.,0.]}]);runtime.start()
    try:
        wait_for(lambda:ready(runtime))
        with runtime.lock:
            start=np.array(runtime._estimate('g')['position_m'][:2]);goal=start+np.array([.35,0.])
            task={'id':'short','task_id':'short','robot_id':'g','kind':'go2','action':'form_triangle',
                  'generation':runtime.generation,'state':'running','phase':'starting',
                  'started':time.monotonic(),'started_simulation_s':runtime.world.data.time,'timeout_s':15.,
                  'formation_goal_m':goal.tolist(),'arrival_tolerance_m':.10,'spacing_m':1.8,
                  'route':[],'next_plan':0.,'last_control':runtime.world.data.time,'traveled_m':0.,
                  'commanded_travel_m':0.,'formation_ids':['short','later']}
            runtime.tasks['short']=task;runtime.active['g']='short'
        wait_for(lambda:runtime.task('short')['state']!='running',timeout=17.)
        result=runtime.task('short')
        assert result['state']=='succeeded',result.get('error')
        assert result['result']['distance_m'] <= .10
        time.sleep(.5)  # Observe the existing command ramp settling after arrival.
        with runtime.lock:final=np.array(runtime._estimate('g')['position_m'][:2])
        assert np.linalg.norm(final-start) > .20
        assert np.linalg.norm(final-goal) <= .18
        assert result['commanded_travel_m'] < 2.
    finally:runtime.close()


def test_landmark_chooses_reachable_alternative_when_radial_viewpoint_is_occupied():
    runtime=Runtime([{'id':'d','name':'Drone','kind':'drone','position':[0.,-1.,0.]},
                     {'id':'s','name':'Scout','kind':'go2','position':[-2.,.8,0.]},
                     {'id':'h','name':'Helper','kind':'go2','position':[-.24,.27,0.]}]);measured(runtime)
    try:
        home=runtime.estimates['d']['position_m'];box=runtime.blueprint['objects'][0]
        center=np.array(box['position'][:2]);direction=np.array(home[:2])-center
        radial=center+direction/np.linalg.norm(direction)*(np.linalg.norm(box['half_size'][:2])+.9)
        with pytest.raises(ValueError,match='too close to peer'):runtime._flight_clear('d',radial)
        started=time.monotonic();goal=runtime._flight_goal('d','north_bench',home,1.8)
        assert time.monotonic()-started < 1.
        assert np.linalg.norm(goal[:2]-radial) > .3
        runtime._flight_clear('d',goal)
        route=runtime._flight_route('d',home,goal)
        assert route and np.allclose(route[-1],goal)
        for i,key in enumerate(('x','y')):
            lo,hi=runtime.flight_planner.blueprint['bounds'][key]
            assert lo <= goal[i] <= hi
    finally:runtime.close()


def test_unreachable_landmark_is_rejected_before_takeoff(monkeypatch):
    runtime=Runtime(drone_specs());measured(runtime);calls=[]
    class Client:
        def __init__(self,*args):
            self.sender=('127.0.0.1',39995,241,190);self.ownership_requested=False;self.released=False
        def takeoff(self,*args):calls.append('takeoff');raise AssertionError('must preflight before takeoff')
        def close(self):pass
    def impossible(*args):raise ValueError('no reachable clear approach')
    monkeypatch.setattr('playground.runtime.DroneClient',Client);monkeypatch.setattr(runtime,'_flight_goal',impossible)
    try:
        identity=runtime.submit_plan(action('drone-1','navigate',target={'landmark':'north_bench'}),'blocked',runtime.generation)['task_ids'][0]
        wait_for(lambda:runtime.task(identity)['state']!='running')
        assert runtime.task(identity)['state']=='failed' and not calls
        assert 'no reachable clear approach' in runtime.task(identity)['error']
        assert not runtime.world.mavlink.vehicles[0].armed
    finally:runtime.close()


def test_flight_compression_retains_tracking_margin_around_helper():
    runtime=Runtime([{'id':'d','name':'Drone','kind':'drone','position':[0.,-1.48,0.]},
                     {'id':'s','name':'Scout','kind':'go2','position':[-1.74,-.91,0.]},
                     {'id':'h','name':'Helper','kind':'go2','position':[-.24,.27,0.]}]);measured(runtime)
    try:
        start=runtime.estimates['d']['position_m'];goal=[.076,1.363,1.8]
        obstacles=[{'position_m':runtime.estimates[name]['position_m'][:2],'radius_m':1.05} for name in ('s','h')]
        assert not runtime._flight_segment_clear(start,[.68,.33,1.8],obstacles)
        route=runtime._flight_route('d',start,goal)
        for a,b in zip([start,*route[:-1]],route):
            assert runtime._flight_segment_clear(a,b,obstacles)
        # The old guard remains .8m; the planner must retain extra space.
        helper=np.array(runtime.estimates['h']['position_m'][:2])
        runtime._flight_clear('d',helper+[.81,0.])
        assert not runtime._flight_segment_clear(helper+[.81,0.],helper+[.82,0.],obstacles)
    finally:runtime.close()


def test_one_metre_relative_endpoint_preserves_exact_target_with_tracking_margin():
    runtime=Runtime([{'id':'d','name':'Drone','kind':'drone','position':[1.,-.8,0.]},
                     {'id':'s','name':'Scout','kind':'go2','position':[-.5,0.,0.]}]);measured(runtime)
    try:
        goal=runtime._peer_goal({'target':{'peer':'s','relation':'behind','distance_m':1.},'altitude_m':1.8},[1.,-.8,.02])
        start=runtime.estimates['d']['position_m'];route=runtime._flight_route('d',start,goal)
        assert np.allclose(route[-1],goal)
        assert np.linalg.norm(goal[:2]-runtime.estimates['s']['position_m'][:2])==pytest.approx(1.)
        obstacle=[{'position_m':runtime.estimates['s']['position_m'][:2],'radius_m':.95}]
        assert all(runtime._flight_segment_clear(a,b,obstacle) for a,b in zip([start,*route[:-1]],route))
    finally:runtime.close()
