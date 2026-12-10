"""Durable Wendy Data records. Call outside physics locks; no simulation time is BOOTTIME."""
import base64
import fcntl
import hashlib
import json
import os
from pathlib import Path
import select
import subprocess
import threading
import time
import uuid


def _json(value):
    return json.dumps(value, separators=(",", ":"), allow_nan=False).encode()


def _atomic(path, content):
    temporary = path.with_suffix(".tmp")
    with temporary.open("wb") as f:
        f.write(content)
        f.flush()
        os.fsync(f.fileno())
    os.replace(temporary, path)
    fd = os.open(path.parent, os.O_RDONLY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


class Recorder:
    def __init__(self, directory, helper=None, *, max_bytes=1 << 30,
                 max_outbox_bytes=16 << 20, timeout=30):
        self.root = Path(directory)
        self.root.mkdir(parents=True, exist_ok=True)
        self.outbox = self.root / "outbox"
        self.outbox.mkdir(exist_ok=True)
        self._lock_file = (self.root / "writer.lock").open("a")
        try:
            fcntl.flock(self._lock_file, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BaseException:
            self._lock_file.close()
            raise
        self.lock = threading.RLock()
        self.state_path = self.root / "state.json"
        self.state = json.loads(self.state_path.read_text()) if self.state_path.exists() else {"run_id": uuid.uuid4().hex, "sequence": 0}
        _atomic(self.state_path, _json(self.state))
        self.max_outbox_bytes, self.timeout = max_outbox_bytes, timeout
        self.helper = str(helper or os.environ.get("WENDY_COOPERATION_RECORD", "/tmp/wendy-cooperation-record"))
        self.export = self.root / ("export-" + uuid.uuid4().hex)
        self.log = (self.root / "helper.log").open("ab")
        self.process = subprocess.Popen([self.helper, "--store", str(self.root / "store"),
            "--export", str(self.export), "--max-bytes", str(max_bytes)],
            stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=self.log, bufsize=0,
            start_new_session=True)
        os.set_blocking(self.process.stdin.fileno(), False)
        self.committed = 0
        self.closed = False
        try:
            self.flush()
        except BaseException:
            self.abort()
            raise

    def _submit(self, kind, payload, stamp, epoch, truth, host):
        sequence = self.state["sequence"]
        raw = _json({"schema": "wendy.cooperation.v1", "run_id": self.state["run_id"],
               "sequence": sequence, "kind": kind, "simulation_ns": stamp, "epoch": epoch,
               "host_monotonic_ns": host, "truth": truth, "payload": payload})
        if len(raw) > 65536:
            raise ValueError("record exceeds 64 KiB; put array/image bytes in blobs")
        if sum(p.stat().st_size for p in self.outbox.glob("*.json")) + len(raw) > self.max_outbox_bytes:
            raise BufferError("recording outbox full")
        self.state["sequence"] += 1
        _atomic(self.state_path, _json(self.state))
        _atomic(self.outbox / f"{sequence:020d}.json", raw)
        self.flush()
        return f'{self.state["run_id"]}/{sequence}'

    def record(self, kind, payload, stamp, epoch, *, blobs=None, truth=False):
        if type(stamp) is not int or stamp < 0 or type(epoch) is not int or epoch < 0:
            raise ValueError("stamp and epoch must be nonnegative integers")
        if kind not in {"frame", "lidar", "pose", "target", "task", "truth", "manifest"}:
            raise ValueError("unsupported record kind")
        if kind == "truth" and not truth:
            raise ValueError("evaluation truth must use truth stream")
        if not isinstance(payload, dict) or "blobs" in payload:
            raise ValueError("payload must be an object; blobs is reserved")
        with self.lock:
            if self.closed:
                raise RuntimeError("recorder closed")
            host = time.monotonic_ns()
            refs = []
            for name, value in (blobs or {}).items():
                content = bytes(value)
                if len(content) > 8 << 20:
                    raise ValueError("blob exceeds 8 MiB")
                chunks = []
                for offset in range(0, len(content), 40 * 1024):
                    chunks.append(self._submit("blob", {"base64": base64.b64encode(content[offset:offset+40*1024]).decode()}, stamp, epoch, truth, host))
                refs.append({"name": str(name), "sha256": hashlib.sha256(content).hexdigest(), "size": len(content), "chunks": chunks})
            return self._submit(kind, {**payload, "blobs": refs}, stamp, epoch, truth, host)

    def flush(self):
        with self.lock:
            for path in sorted(self.outbox.glob("*.json")):
                raw = path.read_bytes()
                pending = memoryview(raw + b"\n")
                deadline = time.monotonic() + self.timeout
                while pending:
                    remaining = deadline - time.monotonic()
                    if remaining <= 0 or not select.select([], [self.process.stdin], [], remaining)[1]:
                        raise TimeoutError("Wendy Data helper backpressure; outbox retained")
                    written = self.process.stdin.write(pending)
                    if written:
                        pending = pending[written:]
                if not select.select([self.process.stdout], [], [], self.timeout)[0]:
                    raise TimeoutError("Wendy Data acknowledgement timed out; outbox retained")
                ack = json.loads(self.process.stdout.readline())
                row = json.loads(raw)
                if ack.get("id") != f'{row["run_id"]}/{row["sequence"]}' or ack.get("state") not in ("COMMITTED", "DUPLICATE"):
                    raise RuntimeError(f"Wendy Data record not committed: {ack}")
                path.unlink()
                self.committed += 1
            return {"committed": self.committed, "pending": len(list(self.outbox.glob("*.json")))}

    def close(self):
        with self.lock:
            if self.closed:
                return self.report
            self.flush()
            self.process.stdin.close()
            if self.process.wait(timeout=self.timeout) != 0:
                raise RuntimeError("Wendy Data export failed; see helper.log")
            self.report = json.loads(subprocess.check_output([self.helper, "--verify-dir", str(self.export)], timeout=self.timeout))
            self.report["export_directory"] = str(self.export)
            _atomic(self.root / "verification.json", _json(self.report))
            self.closed = True
            self.process.stdout.close()
            self.log.close()
            self._lock_file.close()
            return self.report

    def abort(self):
        """Stop the helper without deleting pending records; reopen to retry."""
        with self.lock:
            if self.process.poll() is None:
                self.process.terminate()
                try:
                    self.process.wait(timeout=2)
                except subprocess.TimeoutExpired:
                    self.process.kill()
                    self.process.wait(timeout=2)
            self.process.stdin.close()
            self.process.stdout.close()
            self.log.close()
            self._lock_file.close()
            self.closed = True
            self.report = {"passed": False, "error": "aborted; durable outbox retained"}
