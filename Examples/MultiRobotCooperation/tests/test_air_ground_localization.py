"""Sensor registration tests. Fixture truth is used only to score estimates."""
import json
import math
from pathlib import Path
import sys

import mujoco
import numpy as np
import pytest

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from air_ground.localization import BlueprintLocalizer, box_segments, wrap
from air_ground.physics import World, random_scene


@pytest.fixture(scope='module')
def sensor_world():
    world = World(scene_config=random_scene(123), sensor_mode=True, mavlink_bind=('127.0.0.1', 0))
    yield world
    world.close()


def place_fixture(world, x, y, yaw):
    """Independent physical test initial condition; never passed to estimator."""
    world.reset()
    root = world.robots['inspector'].root_q
    world.data.qpos[root:root+3] = [x, y, .34]
    world.data.qpos[root+3:root+7] = [math.cos(yaw/2), 0., 0., math.sin(yaw/2)]
    mujoco.mj_forward(world.model, world.data)


@pytest.mark.parametrize('pose', [(-2., 1., 0.), (-.5, .4, 1.1), (1., .9, -1.2), (-1.2, -1.5, 2.4)])
def test_global_acquisition_without_pose_hint_and_with_unmapped_clutter(sensor_world, pose):
    world = sensor_world
    place_fixture(world, *pose)
    blueprint, scan = world.blueprint(), world.lidar_capture()
    assert all(v['name'] not in {'red_target', 'red_distractor', 'movable_crate', 'occluder'} for v in blueprint['objects'])
    assert not {'position', 'pose', 'target', 'seed', 'landmarks'} & scan.keys()
    solver = BlueprintLocalizer(blueprint)
    result = solver.estimate(scan)
    assert result['trusted'], result
    assert np.linalg.norm(np.asarray(result['pose'])[:2]-pose[:2]) < .08
    assert abs(wrap(result['pose'][2]-pose[2])) < .035
    assert result['inliers'] >= 35 and result['residual_m'] < .04
    assert np.linalg.eigvalsh(result['covariance']).min() > 0.
    json.dumps(result, allow_nan=False)
    world.data.time += .2
    second = solver.estimate(world.lidar_capture())
    assert second['trusted'] and not second['global_search']
    assert solver.estimate(world.lidar_capture())['reason'] == 'missing or non-increasing scan timestamp'


def scan_segments(segments, pose, stamp=0):
    angles = np.linspace(-np.pi, np.pi, 360, endpoint=False)
    origin = np.asarray(pose[:2])
    direction = np.c_[np.cos(angles+pose[2]), np.sin(angles+pose[2])]
    a, edge = segments[:, 0], segments[:, 1]-segments[:, 0]
    cross = lambda x, y: x[..., 0]*y[..., 1]-x[..., 1]*y[..., 0]
    denom = cross(direction[:, None, :], edge)
    with np.errstate(divide='ignore', invalid='ignore'):
        distance = cross(a-origin, edge)/denom
        along = cross(a-origin, direction[:, None, :])/denom
    distance[(distance <= .15) | (along < 0) | (along > 1)] = np.inf
    ranges = distance.min(axis=1)
    return {'epoch': 1, 'simulation_ns': stamp, 'angles_rad': angles.tolist(),
            'ranges_m': [float(v) if np.isfinite(v) else None for v in ranges], 'max_range_m': 12.,
            'sensor_offset_body_m': [0., 0., 0.], 'noise': {'range_sigma_m': .01}}


def test_symmetric_geometry_abstains_instead_of_selecting_arbitrary_room_heading():
    segments = box_segments([{'position': [0., 0., 0.], 'half_size': [2., 2., 1.]}])
    blueprint = {'segments': segments, 'bounds': {'x': [-1.5, 1.5], 'y': [-1.5, 1.5]}}
    estimate = BlueprintLocalizer(blueprint).estimate(scan_segments(segments, [.3, -.4, .45]))
    assert not estimate['trusted'] and estimate['pose'] is None
    assert estimate['reason'] == 'multiple distinct blueprint matches'


def test_missing_or_uninformative_scan_never_falls_back_to_start_or_previous_pose(sensor_world):
    world = sensor_world
    place_fixture(world, -2., 1., 0.)
    solver = BlueprintLocalizer(world.blueprint())
    assert solver.estimate(world.lidar_capture())['trusted']
    scan = world.lidar_capture()
    scan['simulation_ns'] += 1
    scan['ranges_m'] = [None]*360
    result = solver.estimate(scan)
    assert not result['trusted'] and result['pose'] is None and result['covariance'] is None
    scan['epoch'] += 1
    solver.estimate(scan)
    assert solver.pose is None


def test_seeded_scene_and_noise_stamps_are_separate_from_blueprint(sensor_world):
    assert random_scene(123) == random_scene(123)
    assert random_scene(123)['target_position'] != random_scene(124)['target_position']
    world = sensor_world
    world.reset()
    scan, drone = world.lidar_capture(), world.drone_estimate()
    assert scan['simulation_ns'] == drone['simulation_ns'] == 0
    assert scan['epoch'] == drone['epoch'] == world.epoch
    assert scan['release_simulation_ns'] > scan['simulation_ns']
    assert drone['release_simulation_ns'] == scan['release_simulation_ns']
    assert drone == world.drone_estimate()
    truth = world.data.qpos[world.scout.root_q:world.scout.root_q+3]
    assert not np.array_equal(drone['position'], truth)
    assert np.asarray(drone['covariance']).shape == (6, 6)
    assert np.linalg.eigvalsh(drone['covariance']).min() > 0
    assert scan['imu']['simulation_ns'] == scan['simulation_ns']
    json.dumps({'lidar': scan, 'drone': drone, 'blueprint': world.blueprint(), 'scene': world.scene()}, allow_nan=False)
    marker = world.model.geom('marker_top').id
    target = np.asarray(world.scene_config['target_position'])
    np.testing.assert_allclose(world.model.geom_pos[marker], target+[0., 0., .251])


def test_noisy_mavlink_telemetry_retains_acquisition_time_and_real_flight():
    from pymavlink.dialects.v20 import common as mav
    from test_air_ground_physics import Clock, Wire, advance
    clock = Clock()
    world = World(scene_config=random_scene(123), sensor_mode=True,
                  mavlink_bind=('127.0.0.1', 0), monotonic=clock)
    wire = Wire(world.mavlink.address)
    try:
        advance(world, clock, 1.2, wire=wire)
        wire.command(mav.MAV_CMD_DO_SET_MODE, mav.MAV_MODE_FLAG_GUIDED_ENABLED)
        wire.command(mav.MAV_CMD_COMPONENT_ARM_DISARM, 1.)
        wire.takeoff()
        advance(world, clock, 3.5, wire=wire)
        assert world.snapshot()['robots']['scout']['armed']
        assert world.snapshot()['robots']['scout']['position'][2] > .8
        messages = []
        while True:
            try:
                packet = wire.socket.recv(8192)
            except BlockingIOError:
                break
            messages.extend(mav.MAVLink(None).parse_buffer(packet) or [])
        assert all(m.result == mav.MAV_RESULT_ACCEPTED for m in messages if m.get_type() == 'COMMAND_ACK')
        positions = [m for m in messages if m.get_type() == 'LOCAL_POSITION_NED']
        assert positions
        # All delayed position packets retain acquisition boot time, rather
        # than claiming delivery time as the moment of sensor acquisition.
        last = positions[-1]
        age = clock.now-world.mavlink.boot_wall-last.time_boot_ms/1000
        assert age >= world.noise['message_delay_s']-.005
        measured = np.array([last.y, last.x, -last.z])
        truth = world.data.qpos[world.scout.root_q:world.scout.root_q+3]
        assert not np.array_equal(measured, truth)
        assert np.linalg.norm(measured-truth) < .15
        assert world.robot_contact_steps == 0
        advance(world, clock, 4.5)
        assert world.snapshot()['robots']['scout']['landed']
    finally:
        wire.socket.close()
        world.close()


def test_lidar_distinguishes_observed_free_space_from_sensor_dropout(sensor_world):
    world=sensor_world
    place_fixture(world,-2.,1.,0.)
    scan=world.lidar_capture()
    assert len(scan['beam_status'])==len(scan['ranges_m'])==360
    assert {'hit','clear_to_max_range','dropout'} <= set(scan['beam_status'])
    for value,kind in zip(scan['ranges_m'],scan['beam_status']):
        if kind=='clear_to_max_range':assert value==scan['max_range_m']
        elif kind=='hit':assert scan['min_range_m']<value<scan['max_range_m']
        else:assert value is None and kind in ('dropout','invalid')
    # Missing returns cannot be silently promoted to observations of free space.
    old=world.noise['lidar_dropout']
    try:
        world.noise['lidar_dropout']=1.;world.data.time+=.2
        missing=world.lidar_capture()
        assert set(missing['beam_status'])=={'dropout'}
        assert all(v is None for v in missing['ranges_m'])
    finally:world.noise['lidar_dropout']=old
