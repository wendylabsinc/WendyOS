"""Bounded diagnostic traces. Ground truth never enters localization or control."""

import hashlib
import json
import math
import os
from pathlib import Path
import queue
import re
import threading
import time
from collections import deque


class EpisodeTrace:
    def __init__(self, root, episode, attempt, *, capture_clouds=False, max_rows=40000, max_bytes=64 * 1024**2, queue_size=512):
        if not re.fullmatch(r"[A-Za-z0-9_-]{1,100}", episode) or type(attempt) is not int or not 1 <= attempt <= 100:
            raise ValueError("Invalid trajectory trace identity")
        self.path = Path(root) / "traces" / episode / f"attempt-{attempt:02d}.jsonl"
        self.episode, self.attempt, self.epoch = episode, attempt, None
        self.max_rows, self.max_bytes = max_rows, max_bytes
        self.pending = queue.Queue(maxsize=queue_size)
        self.lock = threading.Lock()
        self.done = threading.Event()
        self.closing = threading.Event()
        self.accepting = True
        self.rows = self.bytes = self.reserved_rows = self.reserved_bytes = 0
        self.dropped = {}
        self.errors = []
        self.digest = hashlib.sha256()
        self.capture_clouds = capture_clouds
        self.first_clouds, self.last_clouds, self.cloud_artifacts = [], deque(maxlen=2), []
        # Publisher pairs are only candidates. Keep the first/last two scans
        # actually referenced by native readiness/status, with their worker pose.
        self.pending_clouds = deque(maxlen=16)
        self.cloud_observations = deque(maxlen=32)
        self.cloud_acknowledgements = deque(maxlen=32)
        self.cloud_counts = {}
        self.worker = threading.Thread(target=self._write, name="episode-trace", daemon=True)
        self.worker.start()
        self.record("trace_open", schema="wendy.g1-trajectory.v1", max_rows=max_rows,
                    max_bytes=max_bytes, ground_truth_usage="Diagnostics/evaluator only; never supplied to controller")

    def bind(self, epoch):
        with self.lock:
            if self.epoch is not None and epoch != self.epoch:
                self.pending_clouds.clear()
                self.cloud_observations.clear()
                self.cloud_acknowledgements.clear()
                self.first_clouds.clear()
                self.last_clouds.clear()
                self._count_cloud("epoch_resets")
            self.epoch = epoch
        self.record("epoch_bound")

    def record(self, kind, *, sample_epoch=None, **fields):
        try:
            with self.lock:
                if not self.accepting:
                    return False
                if sample_epoch is not None and sample_epoch != self.epoch:
                    self.dropped["epoch_mismatch"] = self.dropped.get("epoch_mismatch", 0) + 1
                    return False
                row = dict(kind=kind, episode=self.episode, attempt=self.attempt, epoch=self.epoch,
                           sequence=self.reserved_rows, wall_unix_ns=time.time_ns(), monotonic_ns=time.monotonic_ns(), **fields)
                wire = (json.dumps(row, separators=(",", ":"), allow_nan=False) + "\n").encode()
                reason = ("record_size" if len(wire) > 256 * 1024 else "row_limit" if self.reserved_rows >= self.max_rows
                          else "byte_limit" if self.reserved_bytes + len(wire) > self.max_bytes else None)
                if reason:
                    self.dropped[reason] = self.dropped.get(reason, 0) + 1
                    return False
                try:
                    self.pending.put_nowait(wire)
                except queue.Full:
                    self.dropped["queue_full"] = self.dropped.get("queue_full", 0) + 1
                    return False
                self.reserved_rows += 1
                self.reserved_bytes += len(wire)
                if self.capture_clouds:
                    self._observe_cloud_event(json.loads(wire))
                return True
        except (ValueError, TypeError, OverflowError) as exc:
            self.note_error("encode: " + str(exc))
            return False

    def note_error(self, message):
        with self.lock:
            if len(self.errors) < 10:
                self.errors.append(message)

    def _write(self):
        try:
            self.path.parent.mkdir(parents=True, exist_ok=True)
            with self.path.open("xb") as stream:
                flushed = time.monotonic()
                while not self.closing.is_set() or not self.pending.empty():
                    try:
                        wire = self.pending.get(timeout=.1)
                    except queue.Empty:
                        continue
                    stream.write(wire)
                    with self.lock:
                        self.digest.update(wire)
                        self.rows += 1
                        self.bytes += len(wire)
                    if time.monotonic() - flushed >= .25:
                        stream.flush()
                        flushed = time.monotonic()
                stream.flush()
                os.fsync(stream.fileno())
        except OSError as exc:
            self.note_error("write: " + str(exc))
        finally:
            self.done.set()

    def close(self):
        if self.closing.is_set():
            return self.report()
        self.record("trace_close")
        with self.lock:
            self.accepting = False
        self.closing.set()
        self.worker.join(timeout=3)
        self._save_clouds()
        return self.report()

    def report(self):
        with self.lock:
            return dict(path=str(self.path), epoch=self.epoch, rows=self.rows, bytes=self.bytes,
                        sha256=self.digest.hexdigest(), finalized=self.done.is_set(), complete=self.done.is_set() and not self.errors and not any(v for k, v in self.dropped.items() if k != "epoch_mismatch"),
                        dropped=dict(self.dropped), errors=list(self.errors), max_rows=self.max_rows, max_bytes=self.max_bytes,
                        paired_cloud_capture=dict(schema="wendy.g1-paired-cloud.v2", selection="first2_last2_native_processed",
                            pending_pair_limit=16, point_limit=100000, counts=dict(self.cloud_counts),
                            unmatched_pending_pairs=sum(not row.get("matched") for row in self.pending_clouds)))

    def _count_cloud(self, name):
        self.cloud_counts[name] = self.cloud_counts.get(name, 0) + 1

    @staticmethod
    def _stamp(value, *, seconds=False):
        if type(value) not in (int, float) or not math.isfinite(value) or value <= 0:
            return None
        return round(value * 1e9) if seconds else round(value)

    def _observe_cloud_event(self, row):
        """Called under lock. Messages may arrive in any order; never wait."""
        kind = row["kind"]
        if kind == "observation_received":
            stamp = self._stamp(row.get("cloud_capture_wall_unix_s"), seconds=True)
            if stamp is None:
                self._count_cloud("invalid_worker_stamp")
                return
            self.cloud_observations.append((stamp, row))
        elif kind in ("native_readiness", "native_status"):
            evidence = row.get("readiness") if kind == "native_readiness" else row.get("robot")
            key = "cloud_captured_unix_nanos" if kind == "native_readiness" else "ScanReceivedUnixNanos"
            legacy = "pose_captured_unix_nanos" if kind == "native_readiness" else "PoseCapturedUnixNanos"
            # Separate-rate odometry no longer shares a timestamp with the
            # accepted scan. New runtimes report the actual cloud capture;
            # old combined observations used their pose timestamp for both.
            stamp = self._stamp((evidence or {}).get(key, (evidence or {}).get(legacy)))
            if stamp is None:
                self._count_cloud("invalid_native_stamp")
                return
            self.cloud_acknowledgements.append((stamp, dict(kind=kind, capture_wall_unix_ns=stamp,
                sequence=row["sequence"], wall_unix_ns=row["wall_unix_ns"],
                measurements_ready=(evidence or {}).get("measurements_ready" if kind == "native_readiness" else "MeasurementsReady"))))
        else:
            return
        self._match_clouds()

    def _match_clouds(self):
        for sample in self.pending_clouds:
            if sample.get("matched"):
                continue
            stamp = sample["metadata"]["capture_wall_unix_ns"]
            # ROS seconds traverse float64 in the existing adapter. At current
            # Unix times its round trip is accurate within 512 ns, far below a
            # scan interval. Require one unique capture, never nearest in time.
            observations = [row for at, row in self.cloud_observations if abs(at-stamp) <= 512]
            acknowledgements = [row for at, row in self.cloud_acknowledgements if abs(at-stamp) <= 512]
            if not observations or not acknowledgements:
                continue
            sample["metadata"].update(schema="wendy.g1-paired-cloud.v2", selection="first2_last2_native_processed",
                worker_observation=observations[0], native_acknowledgement=acknowledgements[0])
            sample["matched"] = True
            self._count_cloud("matched_native_clouds")
            selected = {row["metadata"]["capture_wall_unix_ns"]: row for row in [*self.first_clouds, *self.last_clouds, sample]}
            ordered = [selected[key] for key in sorted(selected)]
            self.first_clouds = ordered[:2]
            self.last_clouds = deque(ordered[max(2, len(ordered)-2):], maxlen=2)

    def cloud_pair(self, clean, noisy, source_indices, metadata):
        import numpy as np
        if not self.capture_clouds or not self.accepting:
            return
        if len(clean) > 100000 or len(noisy) > 100000:
            self.note_error("cloud point limit exceeded")
            return
        sample = dict(clean=np.asarray(clean, dtype="<f4").copy(), noisy=np.asarray(noisy, dtype="<f4").copy(),
                      source_indices=np.asarray(source_indices, dtype="<i4").copy(), metadata=dict(metadata))
        with self.lock:
            if not self.accepting:
                return
            if metadata.get("epoch") != self.epoch:
                self._count_cloud("epoch_rejected")
                return
            stamp = self._stamp(metadata.get("capture_wall_unix_ns"))
            if stamp is None:
                self._count_cloud("invalid_publisher_stamp")
                return
            if any(row["metadata"]["capture_wall_unix_ns"] == stamp for row in self.pending_clouds):
                self._count_cloud("duplicate_publisher_stamp")
                return
            if len(self.pending_clouds) == self.pending_clouds.maxlen and not self.pending_clouds[0].get("matched"):
                self._count_cloud("unmatched_pair_evictions")
            self.pending_clouds.append(sample)
            self._count_cloud("publisher_pairs")
            self._match_clouds()

    def _save_clouds(self):
        import numpy as np
        for index, sample in enumerate([*self.first_clouds, *self.last_clouds]):
            path = self.path.with_name(f"attempt-{self.attempt:02d}-cloud-{index:02d}.npz")
            try:
                path.parent.mkdir(parents=True, exist_ok=True)
                with path.open("xb") as stream:
                    np.savez_compressed(stream, clean=sample["clean"], noisy=sample["noisy"],
                                        source_indices=sample["source_indices"], metadata=json.dumps(sample["metadata"], allow_nan=False))
                    stream.flush()
                    os.fsync(stream.fileno())
                self.cloud_artifacts.append(dict(path=str(path), sha256=hashlib.sha256(path.read_bytes()).hexdigest(),
                                                bytes=path.stat().st_size, kind="paired_cloud", **sample["metadata"]))
            except (OSError, ValueError, TypeError) as exc:
                self.note_error("cloud write: " + str(exc))


def cloud_points(message):
    import numpy as np
    offsets = {field.name: field.offset for field in message.fields}
    if message.is_bigendian or message.height != 1 or message.width > 100000:
        raise ValueError("Unsupported diagnostic cloud layout")
    data = np.frombuffer(message.data, count=message.width, dtype=np.dtype(dict(
        names=["x", "y", "z"], formats=["<f4"] * 3,
        offsets=[offsets[n] for n in ("x", "y", "z")], itemsize=message.point_step)))
    return np.column_stack([data[n] for n in ("x", "y", "z")])


def odometry_message(message):
    p, q, twist = message.pose.pose.position, message.pose.pose.orientation, message.twist.twist
    return dict(capture_wall_unix_ns=message.header.stamp.sec * 10**9 + message.header.stamp.nanosec,
                frame=message.header.frame_id, child_frame=message.child_frame_id,
                position=[p.x, p.y, p.z], quaternion_wxyz=[q.w, q.x, q.y, q.z],
                linear_velocity_body=[twist.linear.x, twist.linear.y, twist.linear.z],
                angular_velocity_body=[twist.angular.x, twist.angular.y, twist.angular.z])


def physics_sample(sampler, state, odometry):
    """Use the already-forwarded private ROS sampler, never the live physics data."""
    import mujoco
    import numpy as np

    model, data, sim = sampler.model, sampler.data, sampler.sim
    feet = {}
    body_to_foot = {}
    for name in ("left_ankle_roll_link", "right_ankle_roll_link"):
        try:
            body = model.body(name).id
        except KeyError:
            continue
        feet[name] = dict(body_origin_world=data.xpos[body].tolist(), quaternion_wxyz=data.xquat[body].tolist(), contacts=[])
        for index in range(model.nbody):
            ancestor = index
            while ancestor and ancestor != body:
                ancestor = int(model.body_parentid[ancestor])
            if ancestor == body:
                body_to_foot[index] = name
    for index in range(data.ncon):
        contact = data.contact[index]
        foot_names = {body_to_foot.get(int(model.geom_bodyid[g])) for g in (contact.geom1, contact.geom2)} - {None}
        if not foot_names:
            continue
        force = np.zeros(6)
        mujoco.mj_contactForce(model, data, index, force)
        item = dict(geom_ids=[int(contact.geom1), int(contact.geom2)], position_world=contact.pos.tolist(),
                    normal_world=contact.frame[:3].tolist(), distance_m=float(contact.dist),
                    force_torque_contact_frame=force.tolist())
        for name in foot_names:
            if len(feet[name]["contacts"]) < 32:
                feet[name]["contacts"].append(item)
    return dict(capture_wall_unix_ns=int(state["wall_timestamp_ns"]), sim_time_s=float(state["time"]),
                base=dict(position_world=state["position"].tolist(), quaternion_wxyz=state["quaternion_wxyz"].tolist(),
                          linear_velocity_world=data.qvel[:3].tolist(), linear_velocity_body=state["linear_velocity_body"].tolist(),
                          angular_velocity_body=state["angular_velocity_body"].tolist()),
                com_world=data.subtree_com[sim.body_id].tolist(), feet=feet,
                contact_evidence="Geometry and forces reconstructed by mj_forward on the captured private sampler; not the live solver output",
                ros_odometry=odometry_message(odometry), joint_position=state["joint_position"].tolist(),
                joint_velocity=state["joint_velocity"].tolist(), joint_effort=state["joint_effort"].tolist())
