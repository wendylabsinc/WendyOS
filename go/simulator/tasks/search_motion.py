"""Finite command leases between the standard search process and G1 owner."""

import math
import time
from robot_profile import SEARCH_PROFILE


class SearchMotion:
    def __init__(self, drive, record, *, clock=time.monotonic, wall_clock_ns=time.time_ns, transport=None):
        self.transport = transport
        self.drive = drive
        self.clock = clock
        self.wall_clock_ns = wall_clock_ns
        self.deadline = None
        self.revoked = False
        self.last_id = 0
        self.previous = None
        self.record = record
        record["motion_cycle"] = {"commands": [], "turns": 0, "moves": 0}

    def command(self, value):
        self.tick()
        identifier = value.get("id")
        if type(identifier) is not int or identifier <= self.last_id:
            raise ValueError("Invalid or repeated search command")
        kind = value.get("kind")
        if kind == "stop":
            velocity = (0.0, 0.0, 0.0)
            deadline = None
        elif kind == "move":
            if self.revoked:
                raise ValueError("Standard search command authority expired")
            forward, lateral, yaw, lease = (
                value.get("forward"),
                value.get("lateral", 0.0),
                value.get("yaw"),
                value.get("lease_ms"),
            )
            if any(
                type(v) not in (int, float) or not math.isfinite(v)
                for v in (forward, lateral, yaw, lease)
            ):
                raise ValueError("Search command must have finite velocity and lease")
            lateral_limit = SEARCH_PROFILE.get("lateral_speed", 0) if SEARCH_PROFILE.get("g1_tracking") else 0
            max_lease = 200 if SEARCH_PROFILE.get("g1_tracking") else 500
            if not (abs(forward) <= SEARCH_PROFILE["walk_speed"] and abs(lateral) <= lateral_limit and abs(yaw) <= SEARCH_PROFILE["turn_speed"] and 0 < lease <= max_lease):
                raise ValueError("Search command exceeds the selected robot motion profile")
            velocity = (forward, lateral, yaw)
            received_at = self.clock()
            remaining = lease / 1000
            if SEARCH_PROFILE.get("g1_tracking"):
                expires = value.get("expires_unix_nanos")
                if type(expires) is not int:
                    raise ValueError("G1 search command requires its original expiry")
                remaining = (expires - self.wall_clock_ns()) / 1e9
                if not 0 < remaining <= lease / 1000:
                    raise ValueError("G1 search command expired or has an invalid deadline")
            deadline = received_at + remaining
        else:
            raise ValueError("Unknown search command")
        if self.transport is not None:
            self.transport.send(*velocity, expires_at=deadline)
        else:
            self.drive(*velocity)
        self.deadline = deadline
        self.last_id = identifier
        if velocity != self.previous:
            self.record["motion_cycle"]["commands"].append(
                {"id": identifier, "velocity": list(velocity), "unix_s": time.time()}
            )
            self.previous = velocity

    def tick(self):
        if self.deadline is not None and self.clock() >= self.deadline:
            self.revoked = True
            self.drive(0.0, 0.0, 0.0)
            self.deadline = None
            raise ValueError("Standard search command lease expired")
