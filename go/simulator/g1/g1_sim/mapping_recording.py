"""Bounded durable outbox for live background mapping records.

submit() persists locally and never waits for the agent. Only the worker touches
transport. Pending records keep their bytes, IDs and acquisition times on retry.
"""

import fcntl
import json
import os
from pathlib import Path
import select
import socket as socket_module
import subprocess
import threading
import time
import uuid

SCHEMA = "wendy.background-map.v1"
MAX_PACKET = 128 * 1024
KINDS = {"observation", "localization", "map_revision"}


class QueueFull(RuntimeError):
    """The caller must account for this unsaved observation or retry later."""


def _encoded(value):
    return json.dumps(value, separators=(",", ":"), allow_nan=False).encode()


def _sync_directory(path):
    descriptor = os.open(path, os.O_RDONLY)
    try:
        os.fsync(descriptor)
    finally:
        os.close(descriptor)


def _atomic(path, raw):
    temporary = path.with_suffix(path.suffix + ".tmp")
    with temporary.open("wb") as stream:
        stream.write(raw)
        stream.flush()
        os.fsync(stream.fileno())
    os.replace(temporary, path)
    _sync_directory(path.parent)


class LiveRecorder:
    def __init__(self, binary=None, *, spool_dir, store=None, socket=None, export=None,
                 max_pending_records=128, max_pending_bytes=16 * 1024**2,
                 ack_timeout=5., retry_delay=.25, store_max_bytes=64 * 1024**2):
        if (store is None) == (socket is None) or store is not None and binary is None:
            raise ValueError("choose store plus binary, or an injected recording socket")
        if export is not None and store is None:
            raise ValueError("export requires a local store")
        if not 1 <= max_pending_records <= 10000 or not MAX_PACKET <= max_pending_bytes <= 1024**3:
            raise ValueError("outbox requires 1..10000 records and 128 KiB..1 GiB")
        if not 0 < ack_timeout <= 60 or not 0 < retry_delay <= 60:
            raise ValueError("timeouts must be positive and at most 60 seconds")
        if export is not None and Path(export).exists():
            raise FileExistsError(export)
        self.binary = str(binary) if binary is not None else None
        self.store = str(Path(store).resolve()) if store is not None else None
        self.socket = str(Path(socket).resolve()) if socket is not None else None
        self.export = str(Path(export).resolve()) if export is not None else None
        self.path = Path(spool_dir)
        self.path.mkdir(parents=True, exist_ok=True)
        self.max_records, self.max_bytes = max_pending_records, max_pending_bytes
        self.ack_timeout, self.retry_delay, self.store_max_bytes = ack_timeout, retry_delay, store_max_bytes
        self._condition = threading.Condition()
        self._stop = threading.Event()
        self._accepting, self._closed = True, False
        self._last_error = None
        self._process = None
        self._pending = {}
        self._rejected_ids = set()
        self._guard = (self.path / "owner.lock").open("a+b")
        try:
            fcntl.flock(self._guard.fileno(), fcntl.LOCK_EX | fcntl.LOCK_NB)
            destination = {"store": self.store, "socket": self.socket}
            state_path = self.path / "state.json"
            if state_path.exists():
                self._state = json.loads(state_path.read_bytes())
                if self._state["schema"] != SCHEMA or self._state["destination"] != destination:
                    raise ValueError("outbox schema/destination differs from saved records")
            else:
                self._state = {"schema": SCHEMA, "run_id": uuid.uuid4().hex, "destination": destination,
                               "next_sequence": 0, "ack_sequence": -1, "committed": 0,
                               "duplicates": 0, "rejected": 0, "dropped": 0, "retries": 0}
                _atomic(state_path, _encoded(self._state))
            for path in sorted(self.path.glob("[0-9]" * 20 + ".json")):
                sequence = int(path.stem)
                if sequence <= self._state["ack_sequence"]:
                    path.unlink()
                    continue
                raw = path.read_bytes()
                record = json.loads(raw)
                if (len(raw) > MAX_PACKET or record["schema"] != SCHEMA
                        or record["run_id"] != self._state["run_id"] or record["sequence"] != sequence
                        or sequence >= self._state["next_sequence"]):
                    raise ValueError("outbox record identity or size is invalid")
                self._pending[sequence] = (path, len(raw))
            _sync_directory(self.path)
        except BaseException:
            self._guard.close()
            raise
        self._thread = threading.Thread(target=self._worker, name="mapping-recorder", daemon=True)
        self._thread.start()

    @property
    def run_id(self):
        return self._state["run_id"]

    @property
    def status(self):
        with self._condition:
            return {"state": "closed" if self._closed else "closing" if not self._accepting else "retrying" if self._last_error else "running",
                    "run_id": self.run_id, "pending": len(self._pending),
                    "pending_bytes": sum(size for _, size in self._pending.values()),
                    **{key: self._state[key] for key in ("committed", "duplicates", "rejected", "dropped", "retries")},
                    "last_error": self._last_error, "worker_alive": self._thread.is_alive()}

    def _save_state(self, **changes):
        updated = {**self._state, **changes}
        _atomic(self.path / "state.json", _encoded(updated))
        self._state = updated

    def submit(self, kind, payload, stamp, epoch=0):
        if kind not in KINDS or not isinstance(payload, dict):
            raise ValueError("mapping record requires a supported kind and object payload")
        if type(stamp) is not int or not 0 <= stamp < 2**63 or type(epoch) is not int or not 0 <= epoch < 2**64:
            raise ValueError("acquisition timestamp/epoch must be nonnegative integers")
        with self._condition:
            if not self._accepting:
                raise RuntimeError("recorder is closing")
            sequence = self._state["next_sequence"]
            raw = _encoded({"schema": SCHEMA, "run_id": self.run_id, "sequence": sequence,
                            "kind": kind, "epoch": epoch, "simulation_ns": stamp, "payload": payload})
            if len(raw) > MAX_PACKET:
                raise ValueError("record exceeds 128 KiB; payload was not truncated")
            if len(self._pending) >= self.max_records or sum(size for _, size in self._pending.values()) + len(raw) > self.max_bytes:
                self._save_state(dropped=self._state["dropped"] + 1)
                raise QueueFull("mapping outbox is full; observation was not recorded")
            # Reserve the sequence durably first. A crash may leave a gap, but
            # can never reuse an ID with different content.
            self._save_state(next_sequence=sequence + 1)
            path = self.path / f"{sequence:020d}.json"
            _atomic(path, raw)
            self._pending[sequence] = (path, len(raw))
            self._condition.notify_all()
            return f"{self.run_id}/{sequence}"

    def _start_process(self):
        command = [self.binary]
        command += ["--store", self.store, "--max-bytes", str(self.store_max_bytes)] if self.store else ["--socket", self.socket]
        command += ["--timeout", f"{self.ack_timeout}s"]
        if self.export:
            command += ["--export", self.export]
        self._process = subprocess.Popen(command, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                         stderr=subprocess.DEVNULL, bufsize=0)
        os.set_blocking(self._process.stdin.fileno(), False)
        os.set_blocking(self._process.stdout.fileno(), False)

    def _exchange(self, raw):
        if self.binary is None:
            return self._socket_exchange(raw)
        if self._process is None or self._process.poll() is not None:
            self._stop_process(False)
            self._start_process()
        process = self._process
        pending, response = memoryview(raw + b"\n"), bytearray()
        deadline = time.monotonic() + self.ack_timeout
        while time.monotonic() < deadline and not self._stop.is_set():
            readable, writable, _ = select.select([process.stdout], [process.stdin] if pending else [], [], .05)
            if writable:
                pending = pending[os.write(process.stdin.fileno(), pending):]
            if readable:
                chunk = os.read(process.stdout.fileno(), 4096)
                if not chunk:
                    raise ConnectionError("mapping helper closed before acknowledgement")
                response.extend(chunk)
                if len(response) > 4096:
                    raise ValueError("mapping acknowledgement exceeds 4096 bytes")
                if b"\n" in response:
                    return json.loads(response)
        raise TimeoutError("mapping acknowledgement timed out")

    def _socket_exchange(self, raw):
        from . import recording_pb2 as pb
        row = json.loads(raw)
        record = pb.Record(id=f"{row['run_id']}/{row['sequence']}", payload=raw,
                           timing=pb.SampleTiming(clock=f"MUJOCO_SIMULATION/{row['run_id']}/{row['epoch']}",
                                                  count=1, timestamps_nanos=[row["simulation_ns"]]))
        encoded = record.SerializeToString()
        with socket_module.socket(socket_module.AF_UNIX, socket_module.SOCK_SEQPACKET) as connection:
            connection.settimeout(self.ack_timeout)
            connection.connect(self.socket)
            if connection.send(encoded) != len(encoded):
                raise ConnectionError("incomplete durable mapping packet")
            response = connection.recv(4096)
        if not response:
            raise ConnectionError("recording socket closed before acknowledgement")
        ack = pb.Ack.FromString(response)
        return {"id": ack.id, "state": pb.Ack.State.Name(ack.state), "error": ack.error}

    def _stop_process(self, graceful):
        process, self._process = self._process, None
        if process is None:
            return
        if graceful and process.poll() is None:
            process.stdin.close()
            try:
                process.wait(timeout=self.ack_timeout)
            except subprocess.TimeoutExpired:
                process.kill()
                process.wait()
                self._last_error = "mapping helper did not finalize before timeout"
        elif process.poll() is None:
            process.kill()
            process.wait()
        if graceful and process.returncode:
            self._last_error = f"mapping helper exited with status {process.returncode}"
        if not process.stdin.closed:
            process.stdin.close()
        process.stdout.close()

    def _worker(self):
        try:
            while not self._stop.is_set():
                with self._condition:
                    if not self._pending:
                        self._condition.wait(.1)
                        continue
                    sequence = min(self._pending)
                    path, _ = self._pending[sequence]
                try:
                    raw = path.read_bytes()
                    ack = self._exchange(raw)
                    expected = f"{self.run_id}/{sequence}"
                    if ack.get("id") != expected:
                        raise ValueError("mapping acknowledgement ID mismatch")
                    if ack.get("state") not in {"COMMITTED", "DUPLICATE"}:
                        if ack.get("state") == "REJECTED" and sequence not in self._rejected_ids:
                            with self._condition:
                                self._save_state(rejected=self._state["rejected"] + 1)
                                self._rejected_ids.add(sequence)
                        raise ConnectionError(ack.get("error") or "mapping record was not committed")
                    with self._condition:
                        self._save_state(ack_sequence=sequence, committed=self._state["committed"] + 1,
                                         duplicates=self._state["duplicates"] + int(ack["state"] == "DUPLICATE"))
                        path.unlink()
                        _sync_directory(self.path)
                        del self._pending[sequence]
                        self._last_error = None
                        self._condition.notify_all()
                except Exception as exc:
                    self._stop_process(False)
                    with self._condition:
                        self._last_error = str(exc)
                        self._save_state(retries=self._state["retries"] + 1)
                        self._condition.notify_all()
                    self._stop.wait(self.retry_delay)
        except Exception as exc:
            with self._condition:
                self._last_error = f"outbox persistence failed: {exc}"
                self._accepting = False
        finally:
            self._stop_process(True)
            with self._condition:
                self._closed = True
                self._condition.notify_all()
            self._guard.close()

    def flush(self, timeout=5.):
        deadline = time.monotonic() + max(0., timeout)
        with self._condition:
            while self._pending and not self._closed:
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    return False
                self._condition.wait(remaining)
            return not self._pending

    def close(self, timeout=5.):
        deadline = time.monotonic() + max(0., timeout)
        with self._condition:
            self._accepting = False
        self.flush(max(0., deadline - time.monotonic()))
        self._stop.set()
        with self._condition:
            self._condition.notify_all()
        self._thread.join(max(0., deadline - time.monotonic()))
        return self.status
