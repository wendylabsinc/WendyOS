"""One external MAVLink scout client. No access to simulator state or controls."""
import math
import socket
import time

import numpy as np
from pymavlink.dialects.v20 import common as mav

POSITION_VELOCITY_MASK = 0xDC0
PAD_HEIGHT = .0125


class FlightCancelled(Exception):
    pass


class FlightClient:
    def __init__(self, port, cancelled, check_authority):
        self.socket = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
        self.socket.bind(("127.0.0.1", 0))
        self.socket.connect(("127.0.0.1", port))
        self.socket.setblocking(False)
        self.mav = mav.MAVLink(self, srcSystem=241, srcComponent=190)
        self.cancelled, self.check_authority = cancelled, check_authority
        self.started = time.monotonic()
        self.next_stream = self.next_heartbeat = self.started
        self.measured = self.heartbeat = None
        self.measured_boot_ms = None
        self.target = None
        self.velocity = np.zeros(3)
        self.acks, self.commands = [], []
        self.landing = self.armed_requested = False

    def write(self, data):
        self.socket.send(data)

    @staticmethod
    def ned(point):
        return [point[1], point[0], -point[2]]

    def pump(self):
        if not self.landing:
            if self.cancelled.is_set():
                raise FlightCancelled("mission stopped")
            self.check_authority()
        now = time.monotonic()
        if now >= self.next_heartbeat:
            self.mav.heartbeat_send(mav.MAV_TYPE_GCS, mav.MAV_AUTOPILOT_INVALID, 0, 0, mav.MAV_STATE_ACTIVE)
            self.next_heartbeat = now + .5
        if self.target is not None and now >= self.next_stream:
            stamp = int((now-self.started)*1000) % 2**32
            self.mav.set_position_target_local_ned_send(stamp, 1, 1, mav.MAV_FRAME_LOCAL_NED,
                POSITION_VELOCITY_MASK, *self.ned(self.target), *self.ned(self.velocity),
                0., 0., 0., 0., 0.)
            self.next_stream = now + .04
        for _ in range(128):
            try:
                packet = self.socket.recv(8192)
            except BlockingIOError:
                break
            if not packet or packet[0] != 0xFD:
                continue
            for message in mav.MAVLink(None).parse_buffer(packet) or []:
                if message.get_srcSystem() != 1 or message.get_srcComponent() != 1:
                    continue
                kind = message.get_type()
                if kind == "LOCAL_POSITION_NED":
                    stamp = int(message.time_boot_ms)
                    delta = None if self.measured_boot_ms is None else (stamp-self.measured_boot_ms) % 2**32
                    position = np.array([message.y, message.x, -message.z])
                    # Re-transmission of an old acquisition cannot refresh its lease.
                    if np.isfinite(position).all() and (delta is None or 0 < delta < 2**31):
                        self.measured = (position, now)
                        self.measured_boot_ms = stamp
                elif kind == "HEARTBEAT":
                    self.heartbeat = (bool(message.base_mode & mav.MAV_MODE_FLAG_SAFETY_ARMED), now,
                                      message.autopilot, message.system_status)
                    if self.heartbeat[0] and message.system_status == mav.MAV_STATE_CRITICAL and not self.landing:
                        raise RuntimeError("scout reports a MAVLink failsafe")
                elif kind == "COMMAND_ACK" and message.target_system == 241 and message.target_component == 190:
                    self.acks.append((message.command, message.result))
        time.sleep(.003)

    def position(self):
        if self.measured is None or time.monotonic()-self.measured[1] > .75:
            raise RuntimeError("missing or stale MAVLink scout position")
        return self.measured[0].copy()

    def wait(self, seconds):
        deadline = time.monotonic()+seconds
        while time.monotonic() < deadline:
            self.pump()

    def command(self, command, *, p1=0., point=None):
        if self.landing and not (command == mav.MAV_CMD_NAV_LAND or
                command == mav.MAV_CMD_COMPONENT_ARM_DISARM and p1 == 0.):
            raise RuntimeError("landing cleanup cannot restore flight authority")
        if not self.landing:
            self.check_authority()
            if self.cancelled.is_set():
                raise FlightCancelled("mission stopped before command")
        self.acks.clear()
        if point is None:
            self.mav.command_long_send(1, 1, command, 0, p1, 0., 0., 0., 0., 0., 0.)
        else:
            p = self.ned(point)
            self.mav.command_int_send(1, 1, mav.MAV_FRAME_LOCAL_NED, command, 0, 0,
                0., 0., 0., math.nan, round(p[0]*1e4), round(p[1]*1e4), p[2])
        deadline = time.monotonic()+3.
        while time.monotonic() < deadline:
            self.pump()
            for received, result in self.acks:
                if received == command:
                    self.commands.append({"command": command, "result": result,
                                          "monotonic_ns": time.monotonic_ns()})
                    if result != mav.MAV_RESULT_ACCEPTED:
                        raise RuntimeError(f"MAVLink command {command} rejected: {result}")
                    return
        raise RuntimeError(f"MAVLink command {command} acknowledgement timed out")

    def takeoff(self, height=1.4):
        deadline = time.monotonic()+5.
        while (self.measured is None or self.heartbeat is None) and time.monotonic() < deadline:
            self.pump()
        position = self.position()
        if self.heartbeat is None or self.heartbeat[2] != mav.MAV_AUTOPILOT_GENERIC:
            raise RuntimeError("expected the generic local simulator autopilot")
        if self.heartbeat[0] or position[2] > .08:
            raise RuntimeError("scout must start landed and disarmed")
        self.target = position.copy()
        self.target[2] = height
        self.wait(1.3)
        self.command(mav.MAV_CMD_DO_SET_MODE, p1=mav.MAV_MODE_FLAG_GUIDED_ENABLED)
        self.armed_requested = True
        self.command(mav.MAV_CMD_COMPONENT_ARM_DISARM, p1=1.)
        self.command(mav.MAV_CMD_NAV_TAKEOFF, point=self.target)
        deadline = time.monotonic()+8.
        while time.monotonic() < deadline:
            self.pump()
            if abs(self.position()[2]-height) < .08:
                return
        raise RuntimeError("takeoff not confirmed by altitude telemetry")

    def goto(self, point, observe=None):
        goal = np.asarray(point, dtype=float)
        if not np.isfinite(goal).all() or abs(goal[0]) > 3.5 or abs(goal[1]) > 2.5 or not .5 <= goal[2] <= 2.:
            raise ValueError("scout waypoint exceeds courtyard flight bounds")
        self.target = self.position()
        previous, deadline = time.monotonic(), time.monotonic()+20.
        while time.monotonic() < deadline:
            now = time.monotonic()
            delta = goal-self.target
            distance = np.linalg.norm(delta)
            dt = min(now-previous, .05)
            previous = now
            self.velocity = delta/max(distance, 1e-9)*min(.5, distance/max(dt, .001))
            self.target += self.velocity*dt
            self.pump()
            if observe:
                observation = observe()
                if observation:
                    self.velocity[:] = 0.
                    self.target = self.position()
                    return observation
            if np.linalg.norm(self.position()-goal) < .1 and np.linalg.norm(self.target-goal) < .01:
                self.velocity[:] = 0.
                return None
        raise RuntimeError("scout waypoint arrival timed out")

    def land(self):
        # Cancellation revokes survey motion. Cleanup permits only a measured
        # local LAND and waiting for disarm, never another arm or takeoff.
        self.landing = True
        self.target = None
        self.velocity[:] = 0.
        position = self.position()
        position[2] = PAD_HEIGHT
        self.command(mav.MAV_CMD_NAV_LAND, point=position)
        deadline, requested = time.monotonic()+14., time.monotonic()
        while time.monotonic() < deadline:
            self.pump()
            if self.heartbeat and self.heartbeat[1] >= requested and not self.heartbeat[0] and self.position()[2] < .08:
                # Automatic touchdown stops motors; explicit disarm also
                # releases the protocol owner and timestamp session for replay.
                self.command(mav.MAV_CMD_COMPONENT_ARM_DISARM, p1=0.)
                return self.position()
        raise RuntimeError("landing not confirmed by fresh disarmed telemetry")

    def close(self):
        self.socket.close()
