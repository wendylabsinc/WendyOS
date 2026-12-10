"""Shared collision-world tests with actual Go2 policy and MAVLink rotor inputs."""
import math
import json
from pathlib import Path
import select
import socket
import sys

import mujoco
import numpy as np
import pytest
from pymavlink.dialects.v20 import common as mav

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from air_ground.physics import SCOUT_START, TIMESTEP, World
from drone_formation.choreography import PAD_HEIGHT
from drone_formation.mavlink import POSITION_MASK, enu_to_ned


class Clock:
    now = 100.

    def __call__(self):
        return self.now


class Wire:
    def __init__(self, address):
        self.socket = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
        self.socket.bind(("127.0.0.1", 0))
        self.socket.setblocking(False)
        self.address = address
        self.mav = mav.MAVLink(self, srcSystem=240, srcComponent=190)

    def write(self, data):
        self.socket.sendto(data, self.address)

    def target(self, clock, height=1.):
        self.mav.set_position_target_local_ned_send(round(clock.now*1000), 1, 1,
            mav.MAV_FRAME_LOCAL_NED, POSITION_MASK, *enu_to_ned([-2., -1., height]),
            0., 0., 0., 0., 0., 0., 0., 0.)

    def command(self, command, p1=0.):
        self.mav.command_long_send(1, 1, command, 0, p1, 0., 0., 0., 0., 0., 0.)

    def takeoff(self):
        p = enu_to_ned([-2., -1., 1.])
        self.mav.command_int_send(1, 1, mav.MAV_FRAME_LOCAL_NED, mav.MAV_CMD_NAV_TAKEOFF,
            0, 0, 0., 0., 0., math.nan, round(p[0]*1e4), round(p[1]*1e4), p[2])

    def acknowledgements(self):
        result = []
        while True:
            try:
                packet = self.socket.recv(8192)
            except BlockingIOError:
                return result
            result.extend(m for m in mav.MAVLink(None).parse_buffer(packet) or []
                          if m.get_type() == "COMMAND_ACK")


@pytest.fixture(scope="module")
def shared_world():
    clock = Clock()
    world = World(monotonic=clock, mavlink_bind=("127.0.0.1", 0))
    yield world, clock
    world.close()


@pytest.fixture
def world(shared_world):
    simulation, clock = shared_world
    simulation.reset()
    return simulation, clock


def advance(simulation, clock, seconds, *, wire=None, walking=False):
    for step in range(round(seconds/TIMESTEP)):
        if step % 25 == 0:
            if wire:
                wire.target(clock)
                select.select([simulation.mavlink.socket], [], [], .01)
            if walking:
                simulation.command("inspector", .3, 0., 0.)
        clock.now += TIMESTEP
        simulation.step()


def test_real_udp_takeoff_and_go2_walk_share_one_integrator(world, monkeypatch):
    simulation, clock = world
    wire = Wire(simulation.mavlink.address)
    calls = []
    actual_step = mujoco.mj_step

    def counted_step(model, data):
        calls.append((model, data))
        actual_step(model, data)

    monkeypatch.setattr(mujoco, "mj_step", counted_step)
    try:
        advance(simulation, clock, 2.)
        advance(simulation, clock, 1.2, wire=wire)
        before = simulation.snapshot()
        wire.command(mav.MAV_CMD_DO_SET_MODE, mav.MAV_MODE_FLAG_GUIDED_ENABLED)
        wire.command(mav.MAV_CMD_COMPONENT_ARM_DISARM, 1.)
        wire.takeoff()
        advance(simulation, clock, 4., wire=wire, walking=True)
        after = simulation.snapshot()
        acks = wire.acknowledgements()
        assert len(acks) == 3 and all(m.result == mav.MAV_RESULT_ACCEPTED for m in acks)
        assert after["robots"]["scout"]["position"][2] > .8
        assert after["robots"]["scout"]["armed"]
        inspector = after["robots"]["inspector"]
        # The unchanged Go2 policy travels about 0.43 m at this low request;
        # commanded speed is not an exact measured-velocity guarantee.
        assert inspector["position"][0]-before["robots"]["inspector"]["position"][0] > .3
        assert inspector["mode"] == "moving" and .15 < inspector["position"][2] < .6
        assert np.any(np.abs(inspector["joint_torque"]) > .1)
        assert sum(after["robots"]["scout"]["rotor_thrust"]) > .2
        assert len(calls) == round(7.2/TIMESTEP)
        assert all(model is simulation.model and data is simulation.data for model, data in calls)
        assert simulation.data.time == pytest.approx(7.2)
        assert after["robot_contacts"] == 0
        json.dumps(after, allow_nan=False)
        qpos = simulation.data.qpos.copy()
        simulation.stop()
        np.testing.assert_array_equal(qpos, simulation.data.qpos)
        assert simulation.mavlink.vehicles[0].armed  # Stop cannot bypass MAVLink and disarm in flight.
        assert simulation.snapshot()["robots"]["inspector"]["command"] == [0., 0., 0.]
        advance(simulation, clock, 4.5)  # Lost UDP stream invokes controlled landing.
        final = simulation.snapshot()
        json.dumps(final, allow_nan=False)
        assert final["robots"]["scout"]["landed"]
        assert "lease expired" in final["mavlink"]["vehicles"][0]["last_rejection"]
        assert np.linalg.norm(final["robots"]["inspector"]["linear_velocity_world"][:2]) < .15
    finally:
        wire.socket.close()


def test_namespaced_sensors_actuators_scene_and_reset_preserve_both_robots(world):
    simulation, clock = world
    model, data = simulation.model, simulation.data
    assert (model.nq, model.nv, model.nu, model.na, model.nsensordata) == (26, 24, 16, 4, 13)
    scout, inspector = simulation.robots["scout"], simulation.robots["inspector"]
    assert set(scout.actuators).isdisjoint(inspector.actuators)
    np.testing.assert_array_equal(model.dof_damping[scout.root_v:scout.root_v+6], 0.)
    assert model.body_mass[scout.body_id] == pytest.approx(.027)
    position, velocity, quaternion, rates = simulation.drone_sensors()
    np.testing.assert_allclose(position[0], SCOUT_START)
    np.testing.assert_allclose(quaternion[0], [1., 0., 0., 0.])
    assert not velocity.any() and not rates.any()
    scene = simulation.scene()
    assert scene["environment"] == "open outdoor courtyard"
    assert set(scene["robot_bodies"]) == {"scout", "inspector"}
    assert not any("wall_" in (mujoco.mj_id2name(model, mujoco.mjtObj.mjOBJ_GEOM, i) or "") for i in range(model.ngeom))
    assert any(g["body"] == scout.body_id and g["type"] == "mesh" for g in scene["geoms"])
    assert model.geom_contype[model.geom("red_target").id] != 0
    assert scene["target"]["position"] == [2., 1., .25]
    state = simulation.snapshot()
    json.dumps(state, allow_nan=False)
    json.dumps(scene, allow_nan=False)
    positions = np.asarray(state["body_positions"]).reshape(-1, 3)
    for robot, body in scene["robot_bodies"].items():
        np.testing.assert_allclose(positions[body], state["robots"][robot]["position"])
    with pytest.raises(ValueError, match="MAVLink"):
        simulation.command("scout", .3, 0., 0.)
    simulation.command("inspector", .3, 0., 0.)
    epoch = simulation.epoch
    simulation.reset()
    assert simulation.epoch == epoch+1 and data.time == 0.
    assert not simulation.mavlink.vehicles[0].armed
    assert simulation.snapshot()["robots"]["inspector"]["command"] == [0., 0., 0.]
    np.testing.assert_allclose(data.qpos[scout.root_q:scout.root_q+3], SCOUT_START)


def test_airframe_and_inspector_contacts_are_real_shared_model_contacts(world):
    simulation, clock = world
    scout, inspector = simulation.robots["scout"], simulation.robots["inspector"]
    # A deliberate overlapping initial-condition fixture, not a flight command.
    simulation.data.qpos[scout.root_q:scout.root_q+3] = [-2., 1., .39]
    mujoco.mj_forward(simulation.model, simulation.data)
    roots = {scout.body_id, inspector.body_id}
    pairs = []
    for contact in simulation.data.contact:
        assert 0 <= contact.geom1 < simulation.model.ngeom
        assert 0 <= contact.geom2 < simulation.model.ngeom
        bodies = simulation.model.geom_bodyid[[contact.geom1, contact.geom2]]
        pairs.append(set(simulation.model.body_rootid[bodies]))
    assert roots in pairs
    qacc = simulation.data.qacc.copy()
    contacts = simulation.data.ncon
    simulation.snapshot()
    np.testing.assert_array_equal(simulation.data.qacc, qacc)
    assert simulation.data.ncon == contacts
    clock.now += TIMESTEP
    simulation.step()
    assert simulation.robot_contact_steps == 1
