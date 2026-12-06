#!/usr/bin/env python3
"""Bounded external MAVLink controller. No Simulation or physics object access."""
from __future__ import annotations

import argparse
import json
import math
from pathlib import Path
import socket
import signal
import sys
import time

import numpy as np
from pymavlink.dialects.v20 import common as mav

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from drone_formation.choreography import FlightPlan, PAD_HEIGHT
from drone_formation.mavlink import POSITION_VELOCITY_MASK, enu_to_ned, ned_to_enu


class StopRequested(Exception):
    pass


class SwarmClient:
    def __init__(self, port):
        self.socket = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
        self.socket.bind(("127.0.0.1", 0))
        self.socket.connect(("127.0.0.1", port))
        self.socket.setblocking(False)
        self.mav = mav.MAVLink(self, srcSystem=240, srcComponent=190)
        self.started = time.monotonic()
        self.systems = list(range(1, 13))
        self.positions, self.heartbeats, self.acks = {}, {}, []
        self.targets = None
        self.stop_requested = False
        self.landing = False
        self.velocities = np.zeros((12, 3))
        self.next_stream = self.next_heartbeat = self.next_sample = self.started
        self.receipt = dict(transport="real MAVLink 2 UDP on loopback", control="external deterministic trajectory",
            autopilot="generic MuJoCo rotor controller subset, not PX4 SITL", system_ids=self.systems,
            commands=[], samples=[], result="running")

    def write(self, data):
        self.socket.send(data)

    def pump(self):
        if self.stop_requested and not self.landing:
            raise StopRequested("operator stop")
        now = time.monotonic()
        if now >= self.next_heartbeat:
            self.mav.heartbeat_send(mav.MAV_TYPE_GCS, mav.MAV_AUTOPILOT_INVALID, 0, 0, mav.MAV_STATE_ACTIVE)
            self.next_heartbeat = now+1.
        if self.targets is not None and now >= self.next_stream:
            stamp = int((now-self.started)*1000) % 2**32
            for i, system in enumerate(self.systems):
                self.mav.set_position_target_local_ned_send(stamp, system, 1, mav.MAV_FRAME_LOCAL_NED,
                    POSITION_VELOCITY_MASK, *enu_to_ned(self.targets[i]), *enu_to_ned(self.velocities[i]),
                    0., 0., 0., 0., 0.)
            self.next_stream = now+.05
        for _ in range(256):
            try:
                packet = self.socket.recv(8192)
            except BlockingIOError:
                break
            if not packet or packet[0] != 0xFD:
                continue
            for msg in mav.MAVLink(None).parse_buffer(packet) or []:
                system = msg.get_srcSystem()
                if system not in self.systems:
                    continue
                if msg.get_type() == "LOCAL_POSITION_NED":
                    self.positions[system] = (ned_to_enu([msg.x, msg.y, msg.z]), now, msg.time_boot_ms)
                elif msg.get_type() == "HEARTBEAT":
                    self.heartbeats[system] = (bool(msg.base_mode & mav.MAV_MODE_FLAG_SAFETY_ARMED), now,
                                               msg.autopilot, msg.system_status)
                    if not self.landing and msg.system_status == mav.MAV_STATE_CRITICAL and msg.base_mode & mav.MAV_MODE_FLAG_SAFETY_ARMED:
                        raise RuntimeError(f"drone {system} reports failsafe/critical state")
                elif msg.get_type() == "COMMAND_ACK" and msg.target_system == 240 and msg.target_component == 190:
                    self.acks.append((system, msg.command, msg.result))
        if now >= self.next_sample and len(self.positions) == 12:
            positions = self.current_positions()
            self.receipt["samples"].append(dict(elapsed_s=round(now-self.started, 3),
                enu_positions=positions.round(4).tolist(),
                vehicle_boot_ms=[self.positions[s][2] for s in self.systems],
                max_tracking_error_m=float(np.linalg.norm(positions-self.targets, axis=1).max()) if self.targets is not None else None))
            self.next_sample = now+.5
        time.sleep(.003)

    def current_positions(self):
        now = time.monotonic()
        if len(self.positions) != 12 or any(now-self.positions[s][1] > 1. for s in self.systems):
            raise RuntimeError("missing or stale MAVLink position telemetry")
        return np.array([self.positions[s][0] for s in self.systems])

    def wait(self, seconds):
        until = time.monotonic()+seconds
        while time.monotonic() < until:
            self.pump()

    def command_all(self, command, *, p1=0., points=None):
        self.acks.clear()
        for i, system in enumerate(self.systems):
            if points is None:
                self.mav.command_long_send(system, 1, command, 0, p1, 0., 0., 0., 0., 0., 0.)
            else:
                p = enu_to_ned(points[i])
                self.mav.command_int_send(system, 1, mav.MAV_FRAME_LOCAL_NED, command, 0, 0,
                    0., 0., 0., math.nan, round(p[0]*1e4), round(p[1]*1e4), p[2])
        deadline, acknowledged = time.monotonic()+3., {}
        while time.monotonic() < deadline and len(acknowledged) < 12:
            self.pump()
            for system, received_command, result in self.acks:
                if received_command == command:
                    acknowledged[system] = result
        self.receipt["commands"].append(dict(command=command, elapsed_s=time.monotonic()-self.started,
                                             acknowledgements=acknowledged))
        if len(acknowledged) != 12 or any(result != mav.MAV_RESULT_ACCEPTED for result in acknowledged.values()):
            raise RuntimeError(f"command {command} not accepted by all drones: {acknowledged}")

    def land(self):
        self.landing = True
        positions = self.current_positions()
        positions[:, 2] = PAD_HEIGHT
        self.command_all(mav.MAV_CMD_NAV_LAND, points=positions)
        deadline = time.monotonic()+12.
        while time.monotonic() < deadline:
            self.pump()
            if len(self.heartbeats) == 12 and all(not self.heartbeats[s][0] for s in self.systems):
                if np.max(self.current_positions()[:, 2]) < .08:
                    self.command_all(mav.MAV_CMD_COMPONENT_ARM_DISARM, p1=0.)
                    self.targets = None
                    return
        raise RuntimeError("landing did not complete with disarmed telemetry within 12 seconds")

    def run(self, seconds):
        # Build the planner before enabling the lease. Its assignment work must
        # never interrupt an already armed vehicle's setpoint stream.
        plan = FlightPlan()
        deadline = time.monotonic()+5.
        while len(self.positions) < 12 and time.monotonic() < deadline:
            self.pump()
        positions = self.current_positions()
        if len(self.heartbeats) != 12 or any(v[2] != mav.MAV_AUTOPILOT_GENERIC for v in self.heartbeats.values()):
            raise RuntimeError("expected 12 generic simulator autopilots")
        if np.max(positions[:, 2]) > .08 or any(v[0] for v in self.heartbeats.values()):
            raise RuntimeError("demo requires all drones landed and disarmed")
        self.targets = positions.copy()
        self.targets[:, 2] = 1.3
        self.wait(1.3)
        armed_requested = False
        try:
            self.command_all(mav.MAV_CMD_DO_SET_MODE, p1=mav.MAV_MODE_FLAG_GUIDED_ENABLED)
            armed_requested = True
            self.command_all(mav.MAV_CMD_COMPONENT_ARM_DISARM, p1=1.)
            self.command_all(mav.MAV_CMD_NAV_TAKEOFF, points=self.targets)
            self.wait(4.)
            if np.max(np.abs(self.current_positions()[:, 2]-1.3)) > .2:
                raise RuntimeError("takeoff ACK received but altitude telemetry did not confirm arrival")
            start = time.monotonic()
            while time.monotonic()-start < seconds:
                # The external planner produces setpoints. Only UDP packets
                # enter the simulator; no internal reference/state mutations.
                target, velocity, _ = plan.reference(7.+time.monotonic()-start)
                self.targets, self.velocities = target, velocity
                self.pump()
            self.velocities[:] = 0.
            self.land()
            self.receipt["result"] = "completed_and_landed"
        except BaseException:
            if armed_requested:
                try:
                    self.land()
                    self.receipt["cleanup"] = "landing confirmed"
                except Exception as cleanup_error:
                    self.receipt["cleanup"] = str(cleanup_error)+"; adapter lease remains responsible for controlled landing"
            raise


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--port", type=int, default=14560)
    parser.add_argument("--seconds", type=float, default=30., help="Formation flight duration, 1..78 s; takeoff/landing are additional")
    parser.add_argument("--report", type=Path)
    args = parser.parse_args()
    if not 1 <= args.seconds <= 78 or not 1 <= args.port <= 65535:
        parser.error("seconds must be 1..78 and port must be 1..65535")
    client = SwarmClient(args.port)
    def request_stop(*_):
        client.stop_requested = True
    signal.signal(signal.SIGINT, request_stop)
    signal.signal(signal.SIGTERM, request_stop)
    success = False
    try:
        client.run(args.seconds)
        success = True
    except StopRequested as error:
        client.receipt.update(result="stopped", error=str(error))
        success = client.receipt.get("cleanup") in (None, "landing confirmed")
    except (Exception, KeyboardInterrupt) as error:
        client.receipt.update(result="failed", error=str(error) or type(error).__name__)
    finally:
        client.socket.close()
        client.receipt["elapsed_wall_s"] = time.monotonic()-client.started
        if args.report:
            args.report.parent.mkdir(parents=True, exist_ok=True)
            args.report.write_text(json.dumps(client.receipt, indent=2)+"\n")
        print(json.dumps({k: v for k, v in client.receipt.items() if k != "samples"}, indent=2))
    raise SystemExit(0 if success else 1)


if __name__ == "__main__":
    main()
