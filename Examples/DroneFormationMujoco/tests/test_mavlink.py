"""Real UDP MAVLink packets exercise protocol gates and MuJoCo rotor dynamics."""
import math
import select
import socket

import numpy as np
import pytest
from pymavlink.dialects.v20 import common as mav

from drone_formation.choreography import PAD_HEIGHT
from drone_formation.mavlink import (MavlinkSwarmAdapter, POSITION_MASK, VELOCITY_MASK,
                                    attitude_ned, enu_to_ned, ned_to_enu)
from drone_formation.simulation import Simulation


class Wire:
    def __init__(self, address, system=240):
        self.socket = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
        self.socket.bind(("127.0.0.1", 0))
        self.socket.setblocking(False)
        self.address = address
        self.mav = mav.MAVLink(self, srcSystem=system, srcComponent=190)

    def write(self, data):
        self.socket.sendto(data, self.address)

    def messages(self):
        result = []
        while True:
            try:
                data = self.socket.recv(8192)
            except BlockingIOError:
                return result
            assert data[0] == 0xFD
            result.extend(mav.MAVLink(None).parse_buffer(data) or [])

    def target(self, stamp, system=1, point=(0., 0., 1.), mask=POSITION_MASK, velocity=(0., 0., 0.), frame=mav.MAV_FRAME_LOCAL_NED):
        self.mav.set_position_target_local_ned_send(stamp, system, 1, frame, mask,
            *enu_to_ned(point), *enu_to_ned(velocity), 0., 0., 0., 0., 0.)

    def command(self, command, system=1, p1=0., p2=0.):
        self.mav.command_long_send(system, 1, command, 0, p1, p2, 0., 0., 0., 0., 0.)

    def navigate(self, command, system=1, point=(0., 0., 1.), frame=mav.MAV_FRAME_LOCAL_NED):
        p = enu_to_ned(point)
        self.mav.command_int_send(system, 1, frame, command, 0, 0,
            0., 0., 0., math.nan, round(p[0]*1e4), round(p[1]*1e4), p[2])


@pytest.fixture
def link():
    adapter = MavlinkSwarmAdapter(2, ("127.0.0.1", 0))
    wire = Wire(adapter.address)
    yield adapter, wire
    wire.socket.close()
    adapter.close()


def tick(adapter, seconds, positions=None):
    select.select([adapter.socket], [], [], .01)
    n = len(adapter.vehicles)
    position = np.tile([0., 0., PAD_HEIGHT], (n, 1)) if positions is None else positions
    return adapter.update(.004, seconds, position, np.zeros((n, 3)), np.tile(np.eye(3), (n, 1, 1)),
                          np.zeros((n, 3)), now=adapter.boot_wall+seconds)


def ready(adapter, wire, system=1):
    for i in range(12):
        wire.target(50_000+i*100, system)
        tick(adapter, i*.1)
    wire.command(mav.MAV_CMD_DO_SET_MODE, system, p1=mav.MAV_MODE_FLAG_GUIDED_ENABLED)
    tick(adapter, 1.1)
    wire.command(mav.MAV_CMD_COMPONENT_ARM_DISARM, system, p1=1.)
    tick(adapter, 1.1)
    assert adapter.vehicles[system-1].armed
    return 1.1


def test_coordinate_attitude_and_body_rates_match_ned_frd():
    point = np.array([2., 3., 4.])
    np.testing.assert_equal(enu_to_ned(point), [3., 2., -4.])
    np.testing.assert_equal(ned_to_enu(enu_to_ned(point)), point)
    angles, rates = attitude_ned(np.eye(3), [1., 2., 3.])
    np.testing.assert_allclose(angles, [0., 0., np.pi/2])
    np.testing.assert_equal(rates, [1., -2., -3.])
    yaw = .7
    r = np.array([[np.cos(yaw), -np.sin(yaw), 0.], [np.sin(yaw), np.cos(yaw), 0.], [0., 0., 1.]])
    assert attitude_ned(r, np.zeros(3))[0][2] == pytest.approx(np.pi/2-yaw)


def test_routing_telemetry_mode_prestream_and_command_ack(link):
    adapter, wire = link
    wire.mav.heartbeat_send(mav.MAV_TYPE_GCS, mav.MAV_AUTOPILOT_INVALID, 0, 0, mav.MAV_STATE_ACTIVE)
    wire.command(mav.MAV_CMD_COMPONENT_ARM_DISARM, p1=1.)
    tick(adapter, 0.)
    messages = wire.messages()
    assert {m.get_srcSystem() for m in messages if m.get_type() == "HEARTBEAT"} == {1, 2}
    assert {m.get_type() for m in messages} >= {"HEARTBEAT", "SYS_STATUS", "LOCAL_POSITION_NED", "ATTITUDE", "COMMAND_ACK"}
    ack = next(m for m in messages if m.get_type() == "COMMAND_ACK")
    assert ack.result == mav.MAV_RESULT_TEMPORARILY_REJECTED
    assert (ack.target_system, ack.target_component) == (240, 190)
    ready(adapter, wire)
    assert not adapter.vehicles[1].armed
    assert all(m.result == mav.MAV_RESULT_ACCEPTED for m in wire.messages() if m.get_type() == "COMMAND_ACK")
    wire.command(mav.MAV_CMD_NAV_TAKEOFF)
    wire.command(65500)
    wire.command(mav.MAV_CMD_COMPONENT_ARM_DISARM, system=0, p1=1.)
    tick(adapter, 1.2)
    acks = [m for m in wire.messages() if m.get_type() == "COMMAND_ACK"]
    assert [m.result for m in acks] == [mav.MAV_RESULT_COMMAND_INT_ONLY, mav.MAV_RESULT_UNSUPPORTED]
    wire.command(mav.MAV_CMD_REQUEST_MESSAGE, p1=mav.MAVLINK_MSG_ID_AUTOPILOT_VERSION)
    tick(adapter, 1.2)
    version = next(m for m in wire.messages() if m.get_type() == "AUTOPILOT_VERSION")
    assert version.capabilities & mav.MAV_PROTOCOL_CAPABILITY_SET_POSITION_TARGET_LOCAL_NED


@pytest.mark.parametrize("bad", ["duplicate", "old", "future", "frame", "yaw", "acceleration", "partial", "bounds", "nan", "speed"])
def test_rejected_targets_never_renew_the_lease(link, bad):
    adapter, wire = link
    ready(adapter, wire)
    before = adapter.vehicles[0].last_target
    args = dict(stamp=51_200)
    if bad == "duplicate": args["stamp"] = 51_100
    elif bad == "old": args["stamp"] = 1
    elif bad == "future": args["stamp"] = 60_000
    elif bad == "frame": args["frame"] = mav.MAV_FRAME_BODY_NED
    elif bad == "yaw": args["mask"] = POSITION_MASK & ~mav.POSITION_TARGET_TYPEMASK_YAW_IGNORE
    elif bad == "acceleration": args["mask"] = POSITION_MASK & ~mav.POSITION_TARGET_TYPEMASK_AX_IGNORE
    elif bad == "partial": args["mask"] = POSITION_MASK | mav.POSITION_TARGET_TYPEMASK_X_IGNORE
    elif bad == "bounds": args["point"] = (9., 0., 1.)
    elif bad == "nan": args["point"] = (math.nan, 0., 1.)
    elif bad == "speed": args.update(mask=VELOCITY_MASK, velocity=(2., 0., 0.))
    wire.target(**args)
    tick(adapter, 1.2)
    v = adapter.vehicles[0]
    assert v.last_target == before and v.rejected_targets == 1
    assert v.last_rejection


def test_watchdog_uses_receiver_clock_and_stale_stream_cannot_resume_flight(link):
    adapter, wire = link
    ready(adapter, wire)
    wire.navigate(mav.MAV_CMD_NAV_TAKEOFF)
    tick(adapter, 1.2)
    v = adapter.vehicles[0]
    assert v.mode == "takeoff"
    airborne = np.tile([0., 0., 1.], (2, 1))
    tick(adapter, 1.7, airborne)
    assert v.mode == "failsafe_land" and not v.offboard
    wire.target(51_800)
    tick(adapter, 1.8, airborne)
    assert v.mode == "failsafe_land"  # Fresh setpoints alone cannot re-enable.
    wire.command(mav.MAV_CMD_COMPONENT_ARM_DISARM, p1=0.)
    tick(adapter, 1.8, airborne)
    ack = [m for m in wire.messages() if m.get_type() == "COMMAND_ACK"][-1]
    assert ack.result == mav.MAV_RESULT_TEMPORARILY_REJECTED and v.armed
    adapter.reset()
    assert not any(v.armed or v.offboard for v in adapter.vehicles)


def test_sender_ownership_clock_reset_and_wrap(link):
    adapter, wire = link
    wire.target(2**32-101)
    tick(adapter, 0.)
    wire.target(99)
    tick(adapter, .2)
    assert adapter.vehicles[0].accepted_targets == 2
    other = Wire(adapter.address, system=241)
    try:
        other.target(10)
        tick(adapter, .3)
        assert adapter.vehicles[0].accepted_targets == 2
        wire.command(mav.MAV_CMD_COMPONENT_ARM_DISARM, p1=0.)
        tick(adapter, .3)
        other.target(10)
        tick(adapter, .4)
        assert adapter.vehicles[0].accepted_targets == 3
    finally:
        other.socket.close()


def test_mujoco_takeoff_is_driven_by_udp_rotor_commands_and_reset_revokes_authority(monkeypatch):
    simulation = Simulation(mavlink_bind=("127.0.0.1", 0))
    wire = Wire(simulation.mavlink.address)
    actual_update = simulation.mavlink.update

    def virtual_clock(dt, sim_time, *sensors):
        return actual_update(dt, sim_time, *sensors, now=simulation.mavlink.boot_wall+simulation.elapsed)

    monkeypatch.setattr(simulation.mavlink, "update", virtual_clock)
    # Any fallback to FlightPlan.reference in MAVLink mode is a test failure.
    monkeypatch.setattr(simulation.plan, "reference", lambda *_: pytest.fail("internal flight-plan bypass"))
    try:
        p = simulation.sensors()[0][0].copy()
        p[2] = .7
        for step in range(2800):
            if step % 25 == 0:
                wire.target(step*2, point=p)
            if step == 550:
                wire.command(mav.MAV_CMD_DO_SET_MODE, p1=mav.MAV_MODE_FLAG_GUIDED_ENABLED)
                wire.command(mav.MAV_CMD_COMPONENT_ARM_DISARM, p1=1.)
                wire.navigate(mav.MAV_CMD_NAV_TAKEOFF, point=p)
            simulation.step()
        positions = simulation.sensors()[0]
        assert positions[0, 2] > .55
        assert np.max(positions[1:, 2]) < .05
        assert simulation.data.ctrl[:4].sum() > .1
        assert not simulation.data.ctrl[4:].any()
        acks = [m for m in wire.messages() if m.get_type() == "COMMAND_ACK"]
        assert len(acks) == 3 and all(m.result == mav.MAV_RESULT_ACCEPTED for m in acks)
        # A duplicate arm command must acknowledge without changing flight mode.
        wire.command(mav.MAV_CMD_COMPONENT_ARM_DISARM, p1=1.)
        for _ in range(1900):
            simulation.step()  # Deliberately stop the setpoint stream.
        assert not simulation.mavlink.vehicles[0].armed
        assert simulation.sensors()[0][0, 2] < .05
        assert "lease expired" in simulation.mavlink.vehicles[0].last_rejection
        simulation.reset()
        simulation.step()
        assert not simulation.data.ctrl.any()
    finally:
        wire.socket.close()
        simulation.close()
