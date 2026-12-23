"""A prescribed viewpoint change used as the same stimulus for both localizers."""

import math
import time

from localize_sensors import EpisodeSensors
from robot_profile import SEARCH_PROFILE, ROBOT


class ViewpointTrial:
    def __init__(self, episode, begin, backend, record, config=None):
        self.sensors = EpisodeSensors(episode + "_motion", begin, config=config)
        self.backend = backend
        self.record = record
        self.phase = "observe"
        self.started = None
        self.origin = None
        self.paused = False
        self.done = False
        self.adaptive = (config or {}).get("strategy") == "adaptive-viewpoint"
        self.direction = 0.
        self.speed = .3 if self.adaptive and ROBOT == "go2" else SEARCH_PROFILE["walk_speed"]
        record["motion_trial"] = {
            "kind": "adaptive-viewpoint" if self.adaptive else "prescribed-viewpoint",
            "forward_m": .25 if ROBOT == "go2" else .40,
            "settle_s": 1.0,
            "speed_mps": self.speed,
            "completed": False,
        }

    def step(self, elapsed, drive, pipe):
        self.sensors.spin()
        if self.done:
            return
        if self.phase == "observe":
            if elapsed < 3.0:
                return
            if self.backend == "native":
                pipe.send({"paused": True})
            else:
                self.paused = True
            self.phase = "pause"
            self.started = elapsed
        if self.phase == "pause":
            if not self.paused:
                if elapsed - self.started > 8:
                    raise ValueError("Matcher did not pause for the viewpoint trial")
                return
            if not self.sensors.odom or self.sensors.scan is None:
                return
            self.origin = self.sensors.odom[-1][1].copy()
            if self.adaptive:
                from navigation_control import viewpoint_direction
                self.direction = viewpoint_direction(self.sensors.clearance,
                    self.record["motion_trial"]["forward_m"])
                self.record["motion_trial"]["direction_rad"] = self.direction
            self.phase = "forward"
            self.started = elapsed
        timestamp, pose, _, _, _ = self.sensors.odom[-1]
        if not 0 <= time.time() - timestamp <= 0.5:
            drive(0.0, 0.0, 0.0)
            raise ValueError("Viewpoint trial lost fresh odometry")
        if elapsed - self.started > 8:
            drive(0.0, 0.0, 0.0)
            raise ValueError("Prescribed viewpoint movement exceeded its budget")
        self.record["phase"] = "Prescribed viewpoint · " + self.phase
        if self.phase == "forward":
            distance = math.dist(pose[:2], self.origin[:2])
            if self.adaptive:
                from navigation_control import translation_progress
                distance, cross_track = translation_progress(self.origin, pose, self.direction)
                self.record["motion_trial"]["cross_track_m"] = cross_track
                if abs(cross_track) > .10 or abs(math.remainder(pose[2]-self.origin[2], math.tau)) > math.radians(15):
                    drive(0., 0., 0.)
                    raise ValueError("Viewpoint movement departed its observed corridor")
            self.record["motion_trial"]["measured_forward_m"] = distance
            if distance >= self.record["motion_trial"]["forward_m"]:
                drive(0.0, 0.0, 0.0)
                self.record["motion_trial"]["measured_forward_m"] = distance
                self.phase = "settle"
                self.started = elapsed
                self.origin = pose.copy()
            elif self.sensors.clearance(self.direction + (self.origin[2]-pose[2] if self.adaptive else 0.)) < 0.60:
                drive(0.0, 0.0, 0.0)
                raise ValueError(
                    "LiDAR clearance blocked the prescribed forward movement"
                )
            else:
                direction, angular = self.direction, 0.
                if self.adaptive:
                    error = math.remainder(self.origin[2]-pose[2], math.tau)
                    direction += error
                    if self.sensors.clearance(0, width=math.pi) > .50:
                        angular = max(-SEARCH_PROFILE["turn_speed"], min(SEARCH_PROFILE["turn_speed"], error*1.6))
                    self.record["motion_trial"]["heading_error_rad"] = error
                drive(self.speed*math.cos(direction), self.speed*math.sin(direction), angular)
        if self.phase == "settle" and elapsed - self.started >= 1.0:
            if self.backend == "native":
                pipe.send({"paused": False})
            self.done = True
            self.record["motion_trial"]["completed"] = True
            self.record["motion_trial"]["completed_at_sim_s"] = elapsed

    def close(self):
        self.sensors.close()
