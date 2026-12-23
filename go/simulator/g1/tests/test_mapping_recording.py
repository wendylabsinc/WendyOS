import json
from pathlib import Path
import struct
import subprocess
import time

import pytest

from g1_sim import mapping_recording as recording
from g1_sim import recording_pb2 as pb
from g1_sim.mapping_recording import LiveRecorder, QueueFull


@pytest.fixture(scope="session")
def binary(tmp_path_factory):
    path = tmp_path_factory.mktemp("mapping-helper") / "mapping-record"
    root = Path(__file__).resolve().parents[4]
    subprocess.run(["go", "build", "-o", str(path), "./go/simulator/g1/tools/mapping-record"],
                   cwd=root, check=True, timeout=60)
    return path


def read_records(path):
    result = []
    with path.open("rb") as stream:
        while header := stream.read(8):
            length, _ = struct.unpack(">II", header)
            result.append(pb.StoredRecord.FromString(stream.read(length)))
    return result


def until(predicate, timeout=5.):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if predicate():
            return
        time.sleep(.02)
    raise AssertionError("condition did not become true before timeout")


def test_live_commit_lost_ack_retry_and_export_original_bytes(binary, tmp_path):
    class LostAckOnce(LiveRecorder):
        lose_ack = True

        def _exchange(self, raw):
            ack = super()._exchange(raw)
            if self.lose_ack:
                self.lose_ack = False
                raise ConnectionError("injected lost acknowledgement after actual commit")
            return ack

    output = tmp_path / "capture.wdr"
    writer = LostAckOnce(binary, store=tmp_path / "store", spool_dir=tmp_path / "outbox",
                         export=output, ack_timeout=2., retry_delay=.02)
    payload = {"pose": [1., 2., .3], "confidence": .7, "acquisition_host": {"unix_ns": 1234567}}
    identity = writer.submit("localization", payload, 987654321, epoch=9)
    assert writer.flush(5.)
    assert writer.status["committed"] == 1 and writer.status["duplicates"] == 1
    # Actual Wendy Data bytes already exist while the child still awaits stdin.
    files = list((tmp_path / "store").rglob("*.wdr"))
    assert len(files) == 1 and len(read_records(files[0])) == 1
    assert not output.exists()
    assert writer.close(5.)["state"] == "closed"
    stored = read_records(output)
    assert len(stored) == 1 and stored[0].record.id == identity
    row = json.loads(stored[0].record.payload)
    assert row["payload"] == payload and row["simulation_ns"] == 987654321
    assert stored[0].record.timing.timestamps_nanos == [987654321]
    assert stored[0].record.timing.clock == f"MUJOCO_SIMULATION/{writer.run_id}/9"
    assert not stored[0].record.HasField("client_boottime_nanos")
    assert stored[0].record.boot_id == ""


def test_bounded_outbox_replays_identical_records_after_restart(binary, tmp_path):
    outbox, store = tmp_path / "outbox", tmp_path / "store"
    writer = LiveRecorder(tmp_path / "missing-binary", store=store, spool_dir=outbox,
                          max_pending_records=1, ack_timeout=.1, retry_delay=.02)
    identity = writer.submit("observation", {"sensor": "original"}, 0, epoch=0)
    path = next(outbox.glob("0*.json"))
    original = path.read_bytes()
    with pytest.raises(QueueFull):
        writer.submit("observation", {"sensor": "not accepted"}, 1)
    assert writer.status["dropped"] == 1 and writer.status["pending"] == 1
    started = time.monotonic()
    writer.close(.1)
    assert time.monotonic() - started < .4
    until(lambda: writer.status["state"] == "closed")
    assert path.read_bytes() == original
    restarted = LiveRecorder(binary, store=store, spool_dir=outbox, export=tmp_path / "resumed.wdr")
    assert restarted.flush(5.)
    assert restarted.close(5.)["committed"] == 1
    record = read_records(tmp_path / "resumed.wdr")[0].record
    assert record.id == identity and record.payload == original


def test_journal_quota_preserves_pending_until_storage_available(binary, tmp_path):
    outbox, store = tmp_path / "outbox", tmp_path / "store"
    writer = LiveRecorder(binary, store=store, spool_dir=outbox, store_max_bytes=1024**2,
                          max_pending_records=32, ack_timeout=2., retry_delay=.05)
    for i in range(18):
        writer.submit("observation", {"pixels": "x" * 100000}, i * 100)
    until(lambda: writer.status["rejected"] > 0)
    state = writer.status
    assert state["pending"] > 0 and state["committed"] + state["pending"] == 18
    assert not writer.flush(.05)
    writer.close(.1)
    until(lambda: writer.status["state"] == "closed")
    resumed = LiveRecorder(binary, store=store, spool_dir=outbox, store_max_bytes=2 * 1024**2)
    assert resumed.flush(5.)
    assert resumed.close(5.)["committed"] == 18


def test_direct_socket_uses_official_protobuf_and_original_clock(tmp_path, monkeypatch):
    captured = []

    class Connection:
        def __enter__(self):
            return self

        def __exit__(self, *args):
            pass

        def settimeout(self, value):
            assert value > 0

        def connect(self, path):
            assert path.endswith("mapping.sock")

        def send(self, raw):
            self.record = pb.Record.FromString(raw)
            captured.append(self.record)
            return len(raw)

        def recv(self, size):
            return pb.Ack(id=self.record.id, state=pb.Ack.COMMITTED).SerializeToString()

    monkeypatch.setattr(recording.socket_module, "socket", lambda *args: Connection())
    writer = LiveRecorder(socket=tmp_path / "mapping.sock", spool_dir=tmp_path / "outbox")
    identity = writer.submit("map_revision", {"parent_sha256": "a" * 64, "map_sha256": "b" * 64}, 44, epoch=2)
    assert writer.flush(2.)
    assert writer.close(2.)["committed"] == 1
    assert captured[0].id == identity and captured[0].timing.timestamps_nanos == [44]
    assert captured[0].timing.clock.endswith("/2")
    assert not captured[0].HasField("client_boottime_nanos")


def test_validation_and_exclusive_outbox_owner(tmp_path):
    writer = LiveRecorder(tmp_path / "missing", store=tmp_path / "store", spool_dir=tmp_path / "outbox")
    try:
        with pytest.raises(BlockingIOError):
            LiveRecorder(tmp_path / "missing", store=tmp_path / "store", spool_dir=tmp_path / "outbox")
        for kind, payload, stamp in (("motion", {}, 0), ("observation", {}, -1),
                                     ("observation", {"confidence": float("nan")}, 0),
                                     ("observation", {"image": "x" * recording.MAX_PACKET}, 0)):
            with pytest.raises(ValueError):
                writer.submit(kind, payload, stamp)
        assert writer.status["pending"] == 0
    finally:
        writer.close(2.)
