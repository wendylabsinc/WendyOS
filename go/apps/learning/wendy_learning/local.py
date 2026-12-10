"""Standalone demo transport. File journals are explicitly not Agent acknowledgements."""

from contextlib import contextmanager
import hashlib
import os
from pathlib import Path
import secrets
import struct
import threading

from .contracts import canonical
from .http import Server
from .network import Client
from .recording import crc32c, protocol
from .service import LearningService
from .store import Store


class FileRecorder:
    def __init__(self, directory, device):
        self.directory, self.device = Path(directory), device
        self.directory.mkdir(parents=True, exist_ok=True)
        self.pb, self.lock = protocol(), threading.Lock()

    def record(self, stream, value, **options):
        payload = canonical(value)
        sha = hashlib.sha256(payload).hexdigest()
        identity = hashlib.sha256(canonical({"payload": value, "options": options})).hexdigest()
        stored = self.pb["StoredRecord"](app_id="dev.wendy.learning", stream=stream)
        stored.record.id, stored.record.payload = identity, payload
        if "uncertainty" in options:
            stored.record.uncertainty = options["uncertainty"]
        raw = stored.SerializeToString(deterministic=True)
        with self.lock, (self.directory / (stream + ".wdr")).open("ab") as out:
            out.write(struct.pack("!II", len(raw), crc32c(raw)) + raw)
            out.flush()
            os.fsync(out.fileno())
        return {"device": self.device, "app": "dev.wendy.learning", "service": "", "stream": stream,
                "record_id": identity, "sha256": sha}, payload


@contextmanager
def local_service(directory, device):
    token = secrets.token_urlsafe(32)
    store = Store(Path(directory) / "state")
    server, thread = None, None
    try:
        service = LearningService(store, FileRecorder(Path(directory) / "journal", device))
        server = Server(("127.0.0.1", 0), service, token)
        thread = threading.Thread(target=server.serve_forever)
        thread.start()
        yield Client(f"http://127.0.0.1:{server.server_port}", token)
    finally:
        if thread:
            server.shutdown()
            thread.join()
        if server:
            server.server_close()
        store.close()
