"""Passive measured mapping, room recognition and durable map revision recording.

No motion/control imports. Inputs are body-frame LiDAR, odometry and acquisition
timestamps. Simulator geometry, world poses and semantic object labels are not
accepted by this module. Cameras are retained as evidence, not used as a semantic
object detector. Geometry updates do not retrain the localization scorer.
"""

import base64
from collections import deque
import fcntl
import hashlib
import json
import os
from pathlib import Path

import numpy as np

from .map_localization import PoseTracker
from .map_store import MapStore


def transform_points(points, pose, height=0.):
    points = np.asarray(points, dtype=float)
    c, s = np.cos(pose[2]), np.sin(pose[2])
    result = points.copy()
    result[:, :2] = points[:, :2] @ np.array([[c, s], [-s, c]]) + pose[:2]
    result[:, 2] += height
    return result


def compose_pose(parent, child):
    c, s = np.cos(parent[2]), np.sin(parent[2])
    xy = np.array([[c, -s], [s, c]]) @ np.asarray(child[:2]) + parent[:2]
    return np.array([*xy, (parent[2]+child[2]+np.pi) % (2*np.pi)-np.pi])


def transform_matrix(pose):
    c, s = np.cos(pose[2]), np.sin(pose[2])
    result = np.eye(4)
    result[:2, :2] = [[c, -s], [s, c]]
    result[:2, 3] = pose[:2]
    return result


class BackgroundMapper:
    def __init__(self, directory, recorder, *, min_room_views=8, voxel_size=.10):
        self.directory = Path(directory)
        self.directory.mkdir(parents=True, exist_ok=True)
        self.lock = (self.directory/"mapper.lock").open("a")
        fcntl.flock(self.lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        self.store = MapStore(self.directory/"maps", voxel_size=voxel_size, max_event_bytes=120*1024)
        self.recorder = recorder
        self.min_room_views = min_room_views
        self.tracker = None
        self.epoch = None
        self.last_stamp = None
        self.last_input_epoch = None
        self.local_room = None
        self.local_room_is_local = True
        self.local_views = []
        self.local_capture_ids = []
        self.pending_observations = deque(maxlen=32)
        self.uncertain_count = 0
        self.sequence = 0
        self.epoch_path = self.directory/"session-generation.json"
        self.storage_epoch = int(json.loads(self.epoch_path.read_text())) if self.epoch_path.exists() else 0
        self.clock_path = self.directory/"capture-generation.json"
        self.clock_generation = int(json.loads(self.clock_path.read_text())) if self.clock_path.exists() else 0
        self.cursor_path = self.directory/"recorded-events.json"
        self.recorded_events = json.loads(self.cursor_path.read_text()) if self.cursor_path.exists() else {}
        self.status = dict(state="waiting", room_id=None, observations=0, rejected=0, map_revisions=0,
                           last_error=None, recording={})

    def _rooms(self):
        return {room: self.store.snapshot(room) for room in self.store.list_rooms()}

    def _record_revisions(self):
        # Replay persisted map history after a restart. A crash between submit
        # and cursor sync can repeat an event; its event key remains identical.
        changed = False
        for room in self.store.list_rooms(include_merged=True):
            for event in self.store.history(room, after_revision=self.recorded_events.get(room, 0)):
                encoded = json.dumps(event, sort_keys=True, separators=(",", ":"), allow_nan=False).encode()
                key = hashlib.sha256(encoded).hexdigest()
                self.recorder.submit("map_revision", {"event_id": key, "event": event,
                    "timing_role": "revision metadata; original acquisition times and clock scopes are in evidence records"}, 0, 0)
                self.recorded_events[room] = event["serial"]
                changed = True
                self.status["map_revisions"] += 1
        if changed:
            self._save(self.cursor_path, self.recorded_events)

    def _save(self, path, value):
        temporary = path.with_suffix(".tmp")
        with temporary.open("w") as f:
            json.dump(value, f)
            f.flush()
            os.fsync(f.fileno())
        os.replace(temporary, path)
        fd = os.open(self.directory, os.O_RDONLY)
        try:
            os.fsync(fd)
        finally:
            os.close(fd)

    def process(self, observation):
        try:
            return self._process(observation)
        except Exception as error:
            # A failed update must never reuse a transform or replay receipt
            # with different inputs. The next capture opens a new map frame.
            self.tracker = None
            self.local_room = None
            self.local_views.clear()
            self.local_capture_ids.clear()
            self.pending_observations.clear()
            self.local_room_is_local = True
            self.status.update(state="uncertain", map_pose=None, last_error=str(error))
            raise

    def _process(self, observation):
        required = {"points_body", "origin_body", "odometry", "body_height_m", "epoch", "simulation_ns", "acquisition_host"}
        allowed = required | {"camera", "calibration", "odometry_uncertainty_m", "source"}
        if not required.issubset(observation) or set(observation)-allowed:
            raise ValueError("mapping accepts measured sensors and odometry only; no truth/geometry/room hints")
        points = np.asarray(observation["points_body"], dtype=np.float64)
        origin = np.asarray(observation["origin_body"], dtype=np.float64)
        odometry = np.asarray(observation["odometry"], dtype=np.float64)
        height = float(observation["body_height_m"])
        uncertainty = float(observation.get("odometry_uncertainty_m", 0.))
        epoch, stamp = observation["epoch"], observation["simulation_ns"]
        if (points.ndim != 2 or points.shape[1] != 3 or not 1 <= len(points) <= 1800
                or origin.shape != (3,) or odometry.shape != (3,)
                or not all(np.isfinite(v).all() for v in (points, origin, odometry))
                or not .2 <= height <= 2. or not np.isfinite(uncertainty) or uncertainty < 0
                or type(epoch) is not int or epoch < 0
                or type(stamp) is not int or stamp < 0):
            raise ValueError("invalid measured mapping observation")
        if self.last_input_epoch == epoch and self.last_stamp is not None and stamp <= self.last_stamp:
            self.status["rejected"] += 1
            return dict(self.status, reason="duplicate or reversed acquisition time")
        if self.last_input_epoch is not None and epoch < self.last_input_epoch:
            self.status["rejected"] += 1
            return dict(self.status, reason="stale acquisition epoch")
        self._record_revisions()
        payload = {key: value for key, value in observation.items() if key != "points_body"}
        payload.update(origin_body=origin.tolist(), odometry=odometry.tolist(),
                       points_body={"encoding": "xyz-float32-le", "count": len(points),
                                    "data_base64": base64.b64encode(points.astype("<f4").tobytes()).decode()})
        if self.last_input_epoch != epoch:
            self.clock_generation += 1
            self._save(self.clock_path, self.clock_generation)
        payload["capture_clock_scope"] = f"MUJOCO_SIMULATION/{getattr(self.recorder, 'run_id', 'local')}/{self.clock_generation}"
        capture_id = self.recorder.submit("observation", payload, stamp, self.clock_generation)
        self.last_input_epoch, self.last_stamp = epoch, stamp
        self.status["last_update"] = {}
        self.status["map_pose"] = None
        self.status["localization"] = None
        if uncertainty > .15:
            self.recorder.submit("localization", {"state": "uncertain", "trusted": False,
                "evidence_capture_id": capture_id, "reason": "odometry or floor uncertainty exceeds mapping limit"}, stamp, self.clock_generation)
            self.status.update(state="uncertain", observations=self.status["observations"]+1,
                               last_error="odometry or floor uncertainty exceeds mapping limit")
            self.last_stamp = stamp
            return self.status.copy()
        if epoch != self.epoch or self.tracker is None:
            self.tracker = PoseTracker(floor_z_body=-height)
            self.storage_epoch += 1
            self._save(self.epoch_path, self.storage_epoch)
            self.epoch, self.local_room, self.local_views = epoch, None, []
            self.local_capture_ids = []
            self.pending_observations.clear()
            self.local_room_is_local = True
            self.uncertain_count = 0
        self.last_stamp = stamp
        self.tracker.floor_z_body = -height
        rooms = self._rooms()
        saved = {room: value for room, value in rooms.items() if value["state"] == "accepted"}
        result = self.tracker.update(points, odometry, epoch, saved)
        result = {key: value.tolist() if isinstance(value, np.ndarray) else value for key, value in result.items()}
        self.recorder.submit("localization", {**result, "evidence_capture_id": capture_id,
                                              "algorithm": "measured-structure-icp-v1"}, stamp, self.clock_generation)
        self.sequence += 1
        self.status.update(state=result["state"], room_id=result.get("room_id"),
                           observations=self.status["observations"]+1, last_error=None,
                           localization=result)
        trusted = result.get("local_trusted", result.get("trusted", False))
        trusted = trusted and uncertainty <= .15
        if not trusted:
            self.uncertain_count += 1
            if self.uncertain_count >= 5:
                # Entering an unseen area must not permanently pin observations
                # to the previous room. Start a fresh local map, preserving it.
                self.tracker = None
            self._record_revisions()
            return self.status.copy()
        pose = np.asarray(result["local_pose"])
        pending = dict(capture_id=capture_id, epoch=self.storage_epoch, sequence=self.sequence,
                       timestamp_ns=stamp, origins=transform_points(origin[None], pose, height)[0],
                       endpoints=transform_points(points, pose, height), hits=np.ones(len(points), dtype=bool),
                       clock_scope=payload["capture_clock_scope"],
                       local_quality={"local_trusted": bool(trusted), "odometry_uncertainty_m": uncertainty,
                                      "localization": result})
        recognized = result.get("room_trusted", result.get("trusted", False)) and result.get("room_id")
        if recognized:
            room = result["room_id"]
            room_from_local = np.asarray(result["room_from_local"])
            if self.local_room and self.local_room != room:
                old = self.store.snapshot(self.local_room)
                if old["state"] == "provisional":
                    # The now-confirmed transform also makes the earlier local
                    # measurements usable in the saved room. Replay in original
                    # acquisition order, with one frozen registration receipt.
                    # Count and age bounds limit retrospective odometry drift.
                    replay = []
                    for earlier in self.pending_observations:
                        if (earlier["epoch"] != self.storage_epoch or
                                not 0 < stamp-earlier["timestamp_ns"] <= 30_000_000_000 or
                                not earlier["local_quality"]["local_trusted"] or
                                earlier["local_quality"]["odometry_uncertainty_m"] > .15):
                            continue
                        replay.append(dict(capture_id=earlier["capture_id"], epoch=earlier["epoch"],
                            sequence=earlier["sequence"], timestamp_ns=earlier["timestamp_ns"],
                            origins=transform_points(earlier["origins"][None], room_from_local)[0],
                            endpoints=transform_points(earlier["endpoints"], room_from_local), hits=earlier["hits"],
                            localization_confidence=1., provenance={"registration": result,
                                "registration_evidence_capture_id": capture_id,
                                "original_local_tracking_quality": earlier["local_quality"],
                                "original_capture_clock_scope": earlier["clock_scope"],
                                "replayed_after_room_recognition": True,
                                "confidence_kind": "deterministic geometric acceptance gate; retrospective registration is not calibrated confidence"}))
                    self.store.merge_rooms(self.local_room, room, transform_matrix(room_from_local),
                        trusted=True, provenance={"evidence_capture_id": capture_id, "registration": result},
                        replay_observations=replay)
            self.pending_observations.clear()
            self.local_room = room
            self.local_room_is_local = False
            pose = compose_pose(room_from_local, pose)
        else:
            if self.local_room is not None and not self.local_room_is_local:
                # Local odometry coordinates cannot be written into a saved
                # room while its registration is unresolved.
                self.status["state"] = "uncertain"
                self.status["last_error"] = "saved-room registration unresolved; observations retained"
                self.uncertain_count += 1
                if self.uncertain_count >= 5:
                    self.tracker = None
                return self.status.copy()
            if self.local_room is None:
                self.local_room = self.store.create_room(provenance={"epoch": epoch,
                    "first_capture_id": capture_id, "origin": "measured odometry and LiDAR", "synthetic": True})
            room = self.local_room
            self.pending_observations.append(pending)
        self.uncertain_count = 0
        update = self.store.ingest(room, capture_id=capture_id, epoch=self.storage_epoch, sequence=self.sequence, timestamp_ns=stamp,
            origins=transform_points(origin[None], pose, height)[0],
            endpoints=transform_points(points, pose, height), hits=np.ones(len(points), dtype=bool),
            localization_confidence=1.0, provenance={"localization": result, "simulation_epoch": epoch,
                "capture_source": {"app": "sh.wendy.simulator.mapping" if getattr(self.recorder, "store", None) else "sh.wendy.simulator.g1",
                                   "service": "", "stream": "mapping", "record_id": capture_id,
                                   "clock_scope": payload["capture_clock_scope"],
                                   "durability_at_mapping": "local outbox synced; agent acknowledgement is reported separately",
                                   "raw_retention_seconds": 0 if getattr(self.recorder, "store", None) else 900,
                                   "current_raw_availability": "unverified; raw payload can expire after map revision"},
                "confidence_kind": "deterministic geometric acceptance gate; not learned calibrated probability"})
        if not recognized and result["state"] != "ambiguous":
            if len(self.local_views) < self.min_room_views and all(np.linalg.norm(pose[:2]-v) >= .2 for v in self.local_views):
                self.local_views.append(pose[:2].copy())
                self.local_capture_ids.append(capture_id)
            snapshot = self.store.snapshot(room)
            structure = np.asarray(snapshot["structure"]).reshape(-1, 3)
            elevated = structure[structure[:, 2] > 1.3]
            if (snapshot["state"] == "provisional" and len(self.local_views) >= self.min_room_views
                    and len(elevated) >= 60 and np.linalg.norm(np.ptp(elevated[:, :2], axis=0)) >= 2.):
                if len(saved) < 8:
                    self.store.accept_room(room, localization_structure=self.tracker.export_structure(),
                        provenance={"capture_ids": self.local_capture_ids,
                                    "anchor_source": "bounded measured structural scan map corrected with odometry and ICP"})
                else:
                    self.status["last_error"] = "eight accepted rooms reached; new map retained provisionally"
        self.status.update(room_id=room, map_pose={"room_id": room, "x_m": float(pose[0]),
            "y_m": float(pose[1]), "yaw_rad": float(pose[2]), "body_height_m": height,
            "capture_id": capture_id, "clock_scope": payload["capture_clock_scope"],
            "simulation_ns": stamp}, last_update={k: v for k, v in update.items() if k != "events"})
        self._record_revisions()
        self.status["recording"] = self.recorder.status
        self.status["storage"] = self.store.stats()
        return self.status.copy()

    def close(self):
        try:
            self._record_revisions()
        finally:
            try:
                result = self.recorder.close(timeout=5.)
            finally:
                self.store.close()
                self.lock.close()
        return result
