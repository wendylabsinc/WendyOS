"""MAVLink 2 UDP interface to the MuJoCo rotor controller, not PX4 SITL.

World axes are ENU; MAV_FRAME_LOCAL_NED is [world_y, world_x, -world_z]
relative to the shared arena floor origin. Body FLU becomes MAVLink FRD.
Only loopback UDP is admitted: this unsigned simulator endpoint is not a
hardware connection. The sender's boot clock is anchored on its first target;
leases use receiver monotonic time, independently of accelerated simulation.

Protocol references: https://mavlink.io/en/messages/common.html and
https://docs.px4.io/main/en/flight_modes/offboard . This generic implementation
uses the GUIDED mode flag, not PX4 custom modes. Commands ACK acceptance, not
arrival. Position/velocity targets have no COMMAND_ACK in the MAVLink protocol.
"""
from __future__ import annotations

from dataclasses import dataclass, field
import ipaddress
import math
import socket
import time

import numpy as np
from pymavlink.dialects.v20 import common as mav

from .choreography import PAD_HEIGHT
from .control import SwarmController

NED_FROM_ENU = np.array([[0., 1., 0.], [1., 0., 0.], [0., 0., -1.]])
FLU_FROM_FRD = np.diag([1., -1., -1.])
POSITION_MASK = 0xDF8  # ignore velocity, acceleration, yaw and yaw rate
VELOCITY_MASK = 0xDC7  # ignore position, acceleration, yaw and yaw rate
POSITION_VELOCITY_MASK = 0xDC0
LEASE_SECONDS = .5
PRESTREAM_SECONDS = 1.


def enu_to_ned(value):
    return np.asarray(value) @ NED_FROM_ENU.T


def ned_to_enu(value):
    return np.asarray(value) @ NED_FROM_ENU


def attitude_ned(rotation, rates):
    """Body-FRD to world-NED Euler angles and FRD gyro rates."""
    r = NED_FROM_ENU @ rotation @ FLU_FROM_FRD
    angles = [math.atan2(r[2, 1], r[2, 2]), math.asin(np.clip(-r[2, 0], -1., 1.)),
              math.atan2(r[1, 0], r[0, 0])]
    return angles, np.asarray(rates) * [1., -1., -1.]


@dataclass
class Vehicle:
    system_id: int
    controller: SwarmController = field(default_factory=lambda: SwarmController(1))
    armed: bool = False
    offboard: bool = False
    mode: str = "standby"
    owner: tuple | None = None
    peer: tuple | None = None
    target: np.ndarray | None = None
    velocity: np.ndarray = field(default_factory=lambda: np.zeros(3))
    position_enabled: bool = True
    reference: np.ndarray | None = None
    landing_xy: np.ndarray | None = None
    takeoff_z: float = 0.
    last_target: float = -math.inf
    stream_start: float = 0.
    stream_count: int = 0
    stamp: int | None = None
    stamp_elapsed: float = 0.
    clock_anchor: float = 0.
    accepted_targets: int = 0
    rejected_targets: int = 0
    last_rejection: str | None = None
    last_telemetry: float = -math.inf
    last_heartbeat: float = -math.inf


class _Writer:
    def __init__(self, adapter, vehicle):
        self.adapter, self.vehicle = adapter, vehicle

    def write(self, data):
        if self.vehicle.peer:
            try:
                self.adapter.socket.sendto(data, self.vehicle.peer)
            except (BlockingIOError, OSError):
                self.adapter.dropped_telemetry += 1


class MavlinkSwarmAdapter:
    """Single physics-thread owner. Public update returns real rotor thrusts."""
    def __init__(self, count=12, bind=("127.0.0.1", 14560), system_id_base=1):
        if not ipaddress.ip_address(bind[0]).is_loopback:
            raise ValueError("MAVLink simulator binds only to a literal loopback address")
        if not 1 <= count <= 12 or not 1 <= system_id_base <= 255-count+1:
            raise ValueError("Require 1..12 distinct MAVLink system IDs in 1..255")
        self.socket = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
        self.socket.bind(bind)
        self.socket.setblocking(False)
        self.address = self.socket.getsockname()
        self.vehicles = [Vehicle(system_id_base+i) for i in range(count)]
        self.encoders = [mav.MAVLink(_Writer(self, v), srcSystem=v.system_id,
                                    srcComponent=mav.MAV_COMP_ID_AUTOPILOT1) for v in self.vehicles]
        self.dropped_telemetry = 0
        self.malformed_packets = 0
        self.boot_wall = time.monotonic()
        self.closed = False

    def close(self):
        self.socket.close()
        self.closed = True

    def reset(self):
        # A simulation reset revokes flight authority; it never restores arming.
        for i, old in enumerate(self.vehicles):
            self.vehicles[i] = Vehicle(old.system_id)
            self.encoders[i] = mav.MAVLink(_Writer(self, self.vehicles[i]), srcSystem=old.system_id,
                                           srcComponent=mav.MAV_COMP_ID_AUTOPILOT1)
        for _ in range(256):
            try:
                self.socket.recvfrom(65535)
            except BlockingIOError:
                break

    def status(self):
        return {"protocol": "MAVLink 2 common", "autopilot": "GENERIC simulator subset; not PX4 SITL",
                "endpoint": f"udp://{self.address[0]}:{self.address[1]}",
                "frame": "shared floor origin, NED = [world y, world x, -world z]",
                "lease_seconds": LEASE_SECONDS, "malformed_packets": self.malformed_packets,
                "vehicles": [{"system_id": v.system_id, "armed": v.armed, "mode": v.mode,
                              "offboard": v.offboard, "accepted_targets": v.accepted_targets,
                              "rejected_targets": v.rejected_targets, "last_rejection": v.last_rejection}
                             for v in self.vehicles]}

    @staticmethod
    def _bounded(point):
        return np.isfinite(point).all() and (np.abs(point[:2]) <= 4.).all() and PAD_HEIGHT-.01 <= point[2] <= 3.5

    def _reject(self, v, reason):
        v.rejected_targets += 1
        v.last_rejection = reason

    def _setpoint(self, v, msg, sender, now):
        if v.owner is not None and v.owner != sender:
            return self._reject(v, "another sender owns this vehicle; disarm before changing sender")
        if msg.coordinate_frame != mav.MAV_FRAME_LOCAL_NED:
            return self._reject(v, "only MAV_FRAME_LOCAL_NED is supported")
        if msg.type_mask not in (POSITION_MASK, VELOCITY_MASK, POSITION_VELOCITY_MASK):
            return self._reject(v, "unsupported type_mask: require complete XYZ position/velocity; ignore acceleration, force, yaw and yaw rate")
        position_enabled = msg.type_mask != VELOCITY_MASK
        velocity_enabled = msg.type_mask != POSITION_MASK
        target = ned_to_enu([msg.x, msg.y, msg.z])
        velocity = ned_to_enu([msg.vx, msg.vy, msg.vz]) if velocity_enabled else np.zeros(3)
        if (position_enabled and not self._bounded(target)) or not np.isfinite(velocity).all() or np.linalg.norm(velocity) > 1.5:
            return self._reject(v, "position outside arena or velocity exceeds 1.5 m/s")
        stamp = int(msg.time_boot_ms)
        if v.stamp is not None:
            delta = ((stamp-v.stamp+2**31) % 2**32)-2**31
            elapsed = v.stamp_elapsed+delta/1000.
            age = now-(v.clock_anchor+elapsed)
            if delta <= 0 or not -.1 <= age <= LEASE_SECONDS:
                return self._reject(v, "stale, duplicate, future or reset sender timestamp; disarm to open a new clock session")
        else:
            elapsed = 0.
        if v.stamp is None:
            v.clock_anchor = now
        v.stamp, v.stamp_elapsed = stamp, elapsed
        if now-v.last_target > LEASE_SECONDS:
            v.stream_start, v.stream_count = now, 0
        v.stream_count += 1
        v.last_target = now
        v.owner, v.peer = sender, sender[:2]
        v.target, v.velocity, v.position_enabled = target, velocity, position_enabled
        v.accepted_targets += 1

    def _command(self, index, msg, sender, now, position):
        v, encoder = self.vehicles[index], self.encoders[index]
        command = msg.command
        result = mav.MAV_RESULT_UNSUPPORTED
        owns = v.owner is None or v.owner == sender
        if v.owner is None:
            v.peer = sender[:2]
        if not owns:
            result = mav.MAV_RESULT_DENIED
        elif command == mav.MAV_CMD_COMPONENT_ARM_DISARM and msg.get_type() == "COMMAND_LONG":
            if msg.param2 != 0 or msg.param1 not in (0., 1.):
                result = mav.MAV_RESULT_DENIED  # Force-arm/disarm is intentionally unsupported.
            elif msg.param1 == 0:
                if position[2] > PAD_HEIGHT+.08:
                    result = mav.MAV_RESULT_TEMPORARILY_REJECTED
                else:
                    v.armed, v.offboard, v.mode = False, False, "standby"
                    v.owner, v.stamp = None, None
                    v.stream_count, v.last_target = 0, -math.inf
                    v.controller.reset()
                    result = mav.MAV_RESULT_ACCEPTED
            elif v.armed:
                result = mav.MAV_RESULT_ACCEPTED  # A command retry must not drop an airborne vehicle into idle.
            elif v.offboard and now-v.last_target <= LEASE_SECONDS:
                v.armed, v.mode, v.owner = True, "idle", sender
                v.reference = position.copy()
                result = mav.MAV_RESULT_ACCEPTED
            else:
                result = mav.MAV_RESULT_TEMPORARILY_REJECTED
        elif command == mav.MAV_CMD_DO_SET_MODE and msg.get_type() == "COMMAND_LONG":
            if msg.param1 != mav.MAV_MODE_FLAG_GUIDED_ENABLED or msg.param2 != 0 or msg.param3 != 0:
                result = mav.MAV_RESULT_UNSUPPORTED
            elif now-v.last_target > LEASE_SECONDS or now-v.stream_start < PRESTREAM_SECONDS or v.stream_count < 3:
                result = mav.MAV_RESULT_TEMPORARILY_REJECTED
            else:
                v.offboard, v.owner = True, sender
                if v.armed and v.mode not in ("idle", "standby"):
                    v.mode = "offboard"
                result = mav.MAV_RESULT_ACCEPTED
        elif command in (mav.MAV_CMD_NAV_TAKEOFF, mav.MAV_CMD_NAV_LAND):
            if msg.get_type() != "COMMAND_INT":
                result = mav.MAV_RESULT_COMMAND_INT_ONLY
            elif msg.frame != mav.MAV_FRAME_LOCAL_NED:
                result = mav.MAV_RESULT_UNSUPPORTED_MAV_FRAME
            elif not math.isnan(msg.param4) or msg.param1 != 0 or (not math.isnan(msg.param2) and msg.param2 != 0) or (not math.isnan(msg.param3) and msg.param3 != 0):
                result = mav.MAV_RESULT_UNSUPPORTED
            else:
                target = ned_to_enu([msg.x/1e4, msg.y/1e4, msg.z])
                if not self._bounded(target):
                    result = mav.MAV_RESULT_DENIED
                elif not v.armed:
                    result = mav.MAV_RESULT_TEMPORARILY_REJECTED
                elif command == mav.MAV_CMD_NAV_TAKEOFF:
                    if not v.offboard or now-v.last_target > LEASE_SECONDS or target[2] < .3 or np.linalg.norm(target[:2]-position[:2]) > .15:
                        result = mav.MAV_RESULT_TEMPORARILY_REJECTED
                    else:
                        v.mode, v.takeoff_z = "takeoff", target[2]
                        v.reference = position.copy()
                        result = mav.MAV_RESULT_ACCEPTED
                elif abs(target[2]-PAD_HEIGHT) > .05 or np.linalg.norm(target[:2]-position[:2]) > .15:
                    result = mav.MAV_RESULT_DENIED  # This subset lands at the current XY, on the arena floor.
                else:
                    v.mode, v.offboard, v.landing_xy = "land", False, position[:2].copy()
                    v.reference = position.copy()
                    result = mav.MAV_RESULT_ACCEPTED
        elif command == mav.MAV_CMD_REQUEST_MESSAGE and msg.get_type() == "COMMAND_LONG":
            if msg.param1 == mav.MAVLINK_MSG_ID_AUTOPILOT_VERSION:
                encoder.autopilot_version_send(mav.MAV_PROTOCOL_CAPABILITY_SET_POSITION_TARGET_LOCAL_NED |
                    mav.MAV_PROTOCOL_CAPABILITY_MAVLINK2 | mav.MAV_PROTOCOL_CAPABILITY_COMMAND_INT,
                    0, 0, 0, 0, [0]*8, [0]*8, [0]*8, 0, 0, v.system_id)
                result = mav.MAV_RESULT_ACCEPTED
        # ACK is addressed to the exact originator, not a broadcast or stored peer.
        old_peer, v.peer = v.peer, sender[:2]
        encoder.command_ack_send(command, result, 0, 0, sender[2], sender[3])
        v.peer = old_peer or sender[:2]

    def _poll(self, now, positions):
        for _ in range(64):
            try:
                packet, address = self.socket.recvfrom(8192)
            except BlockingIOError:
                return
            if not ipaddress.ip_address(address[0]).is_loopback or len(packet) > 4096 or not packet or packet[0] != 0xFD:
                self.malformed_packets += 1
                continue
            parser = mav.MAVLink(None)
            parser.robust_parsing = True
            try:
                messages = parser.parse_buffer(packet) or []
            except (ValueError, mav.MAVError):
                self.malformed_packets += 1
                continue
            for msg in messages[:16]:
                kind = msg.get_type()
                if kind == "BAD_DATA":
                    self.malformed_packets += 1
                    continue
                sender = (*address, msg.get_srcSystem(), msg.get_srcComponent())
                if kind == "HEARTBEAT":
                    for v in self.vehicles:
                        if v.peer is None or v.owner is None:
                            v.peer = address
                    continue
                index = next((i for i, v in enumerate(self.vehicles) if v.system_id == getattr(msg, "target_system", -1)), None)
                if index is None or getattr(msg, "target_component", -1) not in (0, mav.MAV_COMP_ID_AUTOPILOT1):
                    continue  # Never arm a swarm through a broadcast command.
                if kind == "SET_POSITION_TARGET_LOCAL_NED":
                    self._setpoint(self.vehicles[index], msg, sender, now)
                elif kind in ("COMMAND_LONG", "COMMAND_INT"):
                    self._command(index, msg, sender, now, positions[index])

    def update(self, dt, sim_time, position, velocity, rotation, rates, now=None):
        now = time.monotonic() if now is None else now
        self._poll(now, position)
        rotors, references = np.zeros((len(self.vehicles), 4)), position.copy()
        for i, v in enumerate(self.vehicles):
            if v.armed and v.offboard and now-v.last_target > LEASE_SECONDS:
                v.mode, v.offboard, v.landing_xy = "failsafe_land", False, position[i, :2].copy()
                v.reference = position[i].copy()
                v.last_rejection = "offboard lease expired; explicit mode command required before resuming"
            if v.reference is None:
                v.reference = position[i].copy()
            desired_velocity = np.zeros(3)
            motors = "off" if not v.armed else "idle"
            if v.armed and v.mode in ("takeoff", "land", "failsafe_land", "offboard"):
                motors = "flight"
                if v.mode == "takeoff":
                    v.reference[2] = min(v.takeoff_z, v.reference[2]+.5*dt)
                    desired_velocity[2] = .5 if v.reference[2] < v.takeoff_z else 0.
                    if abs(position[i, 2]-v.takeoff_z) < .07 and v.reference[2] == v.takeoff_z:
                        v.mode = "offboard"
                elif v.mode in ("land", "failsafe_land"):
                    v.reference[:2] = v.landing_xy
                    v.reference[2] = max(PAD_HEIGHT, v.reference[2]-.35*dt)
                    desired_velocity[2] = -.35 if v.reference[2] > PAD_HEIGHT else 0.
                    if position[i, 2] < PAD_HEIGHT+.035 and abs(velocity[i, 2]) < .2:
                        v.armed, v.offboard, v.mode, motors = False, False, "landed", "off"
                        v.controller.reset()
                else:
                    v.reference = v.target.copy() if v.position_enabled else v.reference+v.velocity*dt
                    if not self._bounded(v.reference):
                        v.mode, v.offboard, v.landing_xy = "failsafe_land", False, position[i, :2].copy()
                        v.reference = position[i].copy()
                        v.last_rejection = "integrated velocity target crossed arena bounds"
                    desired_velocity = v.velocity
            target = (v.reference[None], desired_velocity[None], np.zeros((1, 3)))
            rotors[i] = v.controller.update(dt, position[i:i+1], velocity[i:i+1], rotation[i:i+1],
                rates[i:i+1], target, motors, bool(position[i, 2] > .2))[0]
            references[i] = v.reference
            self._telemetry(i, now, position[i], velocity[i], rotation[i], rates[i])
        return rotors, references

    def _telemetry(self, index, now, position, velocity, rotation, rates):
        v, encoder = self.vehicles[index], self.encoders[index]
        if v.peer is None:
            return
        boot_ms = max(0, int((now-self.boot_wall)*1000)) % 2**32
        if now-v.last_heartbeat >= 1.:
            flags = mav.MAV_MODE_FLAG_STABILIZE_ENABLED
            if v.armed:
                flags |= mav.MAV_MODE_FLAG_SAFETY_ARMED
            if v.offboard:
                flags |= mav.MAV_MODE_FLAG_GUIDED_ENABLED
            state = mav.MAV_STATE_CRITICAL if v.mode == "failsafe_land" else mav.MAV_STATE_ACTIVE if v.armed else mav.MAV_STATE_STANDBY
            encoder.heartbeat_send(mav.MAV_TYPE_QUADROTOR, mav.MAV_AUTOPILOT_GENERIC, flags, 0, state)
            sensors = mav.MAV_SYS_STATUS_SENSOR_3D_GYRO | mav.MAV_SYS_STATUS_SENSOR_XY_POSITION_CONTROL | mav.MAV_SYS_STATUS_SENSOR_Z_ALTITUDE_CONTROL
            encoder.sys_status_send(sensors, sensors, sensors, 0, 65535, -1, -1, 0, 0, 0, 0, 0, 0)
            v.last_heartbeat = now
        if now-v.last_telemetry >= .05:
            p, vel = enu_to_ned(position), enu_to_ned(velocity)
            encoder.local_position_ned_send(boot_ms, *p, *vel)
            angles, body_rates = attitude_ned(rotation, rates)
            encoder.attitude_send(boot_ms, *angles, *body_rates)
            v.last_telemetry = now
