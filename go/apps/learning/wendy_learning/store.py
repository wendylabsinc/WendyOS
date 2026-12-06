"""Bounded local evidence, immutable artifacts, and revisioned activation slots."""

from contextlib import contextmanager
import fcntl
import hashlib
from pathlib import Path
import sqlite3
import threading

from .contracts import (DIGEST, MAX_DOCUMENT, Task, canonical, identifier,
                        evidence_reference, parse_json, reference_key)


class Conflict(ValueError):
    pass


class Store:
    def __init__(self, directory, quota_bytes=256 * 1024 * 1024):
        if not 1024 * 1024 <= quota_bytes <= 1024**3:
            raise ValueError("learning store quota must be 1 MiB..1 GiB")
        root = Path(directory)
        root.mkdir(parents=True, exist_ok=True)
        self.lockfile = (root / "learning.lock").open("a")
        try:
            fcntl.flock(self.lockfile, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BaseException:
            self.lockfile.close()
            raise
        self.lock = threading.RLock()
        self.quota_bytes = quota_bytes
        self.db = sqlite3.connect(root / "learning.sqlite", check_same_thread=False, isolation_level=None)
        self.db.execute("PRAGMA journal_mode=WAL")
        self.db.execute("PRAGMA synchronous=FULL")
        self.db.execute("PRAGMA busy_timeout=5000")
        self.db.execute("PRAGMA wal_autocheckpoint=256")
        self.db.execute(f"PRAGMA max_page_count={quota_bytes // 4096}")
        self.db.executescript("""
            CREATE TABLE IF NOT EXISTS objects(digest TEXT PRIMARY KEY, kind TEXT NOT NULL, payload BLOB NOT NULL);
            CREATE TABLE IF NOT EXISTS records(identity BLOB PRIMARY KEY, reference BLOB NOT NULL, payload BLOB NOT NULL);
            CREATE TABLE IF NOT EXISTS slots(task TEXT PRIMARY KEY, revision INTEGER NOT NULL, body BLOB NOT NULL);
            CREATE TABLE IF NOT EXISTS jobs(id TEXT PRIMARY KEY, request BLOB NOT NULL, body BLOB NOT NULL);
        """)

    def close(self):
        with self.lock:
            self.db.close()
            self.lockfile.close()

    @contextmanager
    def transaction(self):
        with self.lock:
            self.db.execute("BEGIN IMMEDIATE")
            try:
                yield
                self.db.execute("COMMIT")
            except BaseException:
                self.db.execute("ROLLBACK")
                raise

    def _capacity(self, additional):
        total = self.db.execute("SELECT COALESCE(SUM(length(payload)),0) FROM objects").fetchone()[0]
        total += self.db.execute("SELECT COALESCE(SUM(length(payload)+length(reference)+length(identity)),0) FROM records").fetchone()[0]
        total += self.db.execute("SELECT COALESCE(SUM(length(body)),0) FROM slots").fetchone()[0]
        if total + additional > self.quota_bytes * .9:
            raise ValueError("learning store quota exhausted")

    def put_records(self, records):
        prepared = []
        total = 0
        for ref, payload in records:
            evidence_reference(ref)
            if not isinstance(payload, bytes) or not 1 <= len(payload) <= 1024 * 1024:
                raise ValueError("invalid retained payload size")
            if hashlib.sha256(payload).hexdigest() != ref["sha256"]:
                raise ValueError("retained payload checksum mismatch")
            total += len(payload)
            if total > MAX_DOCUMENT:
                raise ValueError("record import exceeds byte budget")
            prepared.append((canonical(reference_key(ref)), canonical(ref), payload))
        with self.transaction():
            for identity, ref, payload in prepared:
                old = self.db.execute("SELECT reference,payload FROM records WHERE identity=?", (identity,)).fetchone()
                if old is not None:
                    if old != (ref, payload):
                        raise Conflict("retained record identity has different contents")
                    continue
                self._capacity(len(identity) + len(ref) + len(payload))
                self.db.execute("INSERT INTO records VALUES (?,?,?)", (identity, ref, payload))

    def read_record(self, ref):
        identity = canonical(reference_key(ref))
        with self.lock:
            row = self.db.execute("SELECT reference,payload FROM records WHERE identity=?", (identity,)).fetchone()
        if row is None or row[0] != canonical(ref):
            raise ValueError("requested evidence is unavailable")
        if hashlib.sha256(row[1]).hexdigest() != ref["sha256"]:
            raise ValueError("retained evidence checksum mismatch")
        return row[1]

    def put(self, kind, value):
        if kind not in ("dataset", "candidate", "evaluation"):
            raise ValueError("invalid artifact kind")
        payload = canonical(value)
        if len(payload) > MAX_DOCUMENT:
            raise ValueError("artifact exceeds byte budget")
        sha = hashlib.sha256(payload).hexdigest()
        with self.transaction():
            old = self.db.execute("SELECT kind,payload FROM objects WHERE digest=?", (sha,)).fetchone()
            if old:
                if old != (kind, payload):
                    raise Conflict("artifact content or type mismatch")
                return sha
            self._capacity(len(payload))
            self.db.execute("INSERT INTO objects VALUES (?,?,?)", (sha, kind, payload))
        return sha

    def get(self, kind, sha):
        if not isinstance(sha, str) or not DIGEST.fullmatch(sha):
            raise ValueError("artifact requires a SHA-256 digest")
        with self.lock:
            row = self.db.execute("SELECT kind,payload FROM objects WHERE digest=?", (sha,)).fetchone()
        if row is None or row[0] != kind:
            raise ValueError("artifact is unavailable")
        if hashlib.sha256(row[1]).hexdigest() != sha:
            raise ValueError("artifact checksum mismatch")
        return parse_json(row[1])

    def slot(self, task_id):
        with self.lock:
            row = self.db.execute("SELECT body FROM slots WHERE task=?", (task_id,)).fetchone()
        return parse_json(row[0]) if row else None

    def bind(self, task, expected_revision):
        """Bindings are explicit configuration. A changed dependency deactivates the model."""
        Task.parse(task.document())
        with self.transaction():
            current = self.slot(task.id)
            revision = current["revision"] if current else 0
            if type(expected_revision) is not int or expected_revision != revision:
                raise Conflict("binding revision changed")
            if current and current["task"] == task.document():
                return current
            if not current and self.db.execute("SELECT COUNT(*) FROM slots").fetchone()[0] >= 128:
                raise ValueError("task binding capacity exceeded")
            state = {"task": task.document(), "revision": revision + 1, "active": None,
                     "previous": current["active"] if current else None, "evaluation": None,
                     "status": "untrained" if current is None else "context_changed"}
            self._capacity(len(canonical(state)))
            self.db.execute("INSERT OR REPLACE INTO slots VALUES (?,?,?)", (task.id, state["revision"], canonical(state)))
            return state

    def activate(self, task, candidate_sha, evaluation_sha, expected_revision, receipt):
        evidence_reference(receipt)
        with self.transaction():
            current = self.slot(task.id)
            if current is None or current["revision"] != expected_revision or current["task"] != task.document():
                raise Conflict("binding changed during validation or recording")
            state = {**current, "revision": current["revision"] + 1, "active": candidate_sha,
                     "previous": current["active"], "evaluation": evaluation_sha, "status": "active",
                     "activation_receipt": receipt}
            self.db.execute("UPDATE slots SET revision=?,body=? WHERE task=?",
                            (state["revision"], canonical(state), task.id))
            return state

    def deactivate(self, task_id, expected_revision, reason):
        with self.transaction():
            current = self.slot(task_id)
            if current is None or current["revision"] != expected_revision:
                raise Conflict("binding revision changed")
            state = {**current, "revision": current["revision"] + 1, "active": None,
                     "previous": current["active"], "status": reason}
            self.db.execute("UPDATE slots SET revision=?,body=? WHERE task=?",
                            (state["revision"], canonical(state), task_id))
            return state

    def inventory(self):
        with self.lock:
            return {"artifacts": [{"sha256": sha, "kind": kind, "bytes": size}
                                  for sha, kind, size in self.db.execute("SELECT digest,kind,length(payload) FROM objects ORDER BY digest LIMIT 1000")],
                    "tasks": [parse_json(row[0]) for row in self.db.execute("SELECT body FROM slots ORDER BY task")],
                    "records": self.db.execute("SELECT COUNT(*) FROM records").fetchone()[0]}

    def create_job(self, job_id, request):
        identifier(job_id, "job id")
        with self.transaction():
            old = self.db.execute("SELECT request,body FROM jobs WHERE id=?", (job_id,)).fetchone()
            if old:
                if old[0] != canonical(request):
                    raise Conflict("job id already names a different request")
                return parse_json(old[1]), False
            if self.db.execute("SELECT COUNT(*) FROM jobs").fetchone()[0] >= 1024:
                raise ValueError("job history capacity exceeded")
            state = {"id": job_id, "state": "queued", "request": request}
            self.db.execute("INSERT INTO jobs VALUES (?,?,?)", (job_id, canonical(request), canonical(state)))
            return state, True

    def job(self, job_id):
        with self.lock:
            row = self.db.execute("SELECT body FROM jobs WHERE id=?", (job_id,)).fetchone()
        if not row:
            raise ValueError("unknown training job")
        return parse_json(row[0])

    def update_job(self, job_id, state, **fields):
        with self.transaction():
            value = {**self.job(job_id), **fields, "state": state}
            self.db.execute("UPDATE jobs SET body=? WHERE id=?", (canonical(value), job_id))
            return value

    def recover_jobs(self):
        with self.transaction():
            for job_id, raw in self.db.execute("SELECT id,body FROM jobs").fetchall():
                value = parse_json(raw)
                if value["state"] in ("queued", "running"):
                    value.update(state="interrupted", error="service restarted before a completed result was committed")
                    self.db.execute("UPDATE jobs SET body=? WHERE id=?", (canonical(value), job_id))
