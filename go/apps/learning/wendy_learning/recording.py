"""Wendy Data durable sockets and checksummed .wdr exports."""

import hashlib
import os
from pathlib import Path
import socket
import struct

from google.protobuf import descriptor_pool, message_factory

from .contracts import MAX_DOCUMENT, canonical, identifier


MAX_RECORD = 1024 * 1024
MAX_EXPORT_RECORD = MAX_RECORD + 64 * 1024


def protocol(descriptor=None):
    path = Path(descriptor or os.environ.get("WENDY_RECORDING_DESCRIPTOR", Path(__file__).with_name("recording.desc")))
    pool = descriptor_pool.DescriptorPool()
    pool.AddSerializedFile(path.read_bytes())
    return {name: message_factory.GetMessageClass(pool.FindMessageTypeByName("wendy.agent.apps.v1." + name))
            for name in ("Record", "Ack", "StoredRecord", "SampleTiming", "TimeSeriesBatch")}


def crc32c(raw):
    value = 0xFFFFFFFF
    for byte in raw:
        value ^= byte
        for _ in range(8):
            value = (value >> 1) ^ (0x82F63B78 if value & 1 else 0)
    return value ^ 0xFFFFFFFF


def read_export(source, device, pb, max_bytes=MAX_DOCUMENT):
    """The caller supplies the device identity from its authenticated export.

    StoredRecord carries the app/service/stream identity, not a device signature.
    No data is reclaimed by this reader; import commits must finish first.
    """
    identifier(device, "export device")
    total = 0
    while header := source.read(8):
        if len(header) != 8:
            raise ValueError("truncated export header")
        length, checksum = struct.unpack("!II", header)
        if not 0 < length <= MAX_EXPORT_RECORD:
            raise ValueError("invalid export record length")
        total += length + 8
        if total > max_bytes:
            raise ValueError("export exceeds byte budget")
        raw = source.read(length)
        if len(raw) != length or crc32c(raw) != checksum:
            raise ValueError("truncated or corrupt export")
        stored = pb["StoredRecord"].FromString(raw)
        if not stored.HasField("record") or not stored.record.payload:
            raise ValueError("export record has no payload")
        ref = {"device": device, "app": stored.app_id, "service": stored.service, "stream": stored.stream,
               "record_id": stored.record.id, "sha256": hashlib.sha256(stored.record.payload).hexdigest()}
        yield ref, bytes(stored.record.payload), stored


class Recorder:
    def __init__(self, directory, device, app="dev.wendy.learning", service="", descriptor=None):
        self.directory = Path(directory)
        self.device, self.app, self.service = device, app, service
        identifier(device, "recording device")
        identifier(app, "recording app")
        if service:
            identifier(service, "recording service")
        self.pb = protocol(descriptor)

    def record(self, stream, value, *, uncertainty=None, inputs=(), timing=None):
        payload = canonical(value)
        # Identity includes the complete envelope semantics, so retries never retimestamp.
        identity = hashlib.sha256(canonical({"payload": value, "uncertainty": uncertainty,
                                             "inputs": list(inputs), "timing": timing})).hexdigest()
        record = self.pb["Record"](id=identity, payload=payload)
        if uncertainty is not None:
            if not isinstance(uncertainty, (float, int)) or not 0 <= uncertainty <= 1:
                raise ValueError("uncertainty must be in [0, 1]")
            record.uncertainty = uncertainty
        if len(inputs) > 32:
            raise ValueError("too many model sample references")
        for source, sample in inputs:
            record.inputs.add(source_id=source, sample_id=sample)
        if timing is not None:
            record.timing.CopyFrom(self.pb["SampleTiming"](**timing))
        raw = record.SerializeToString(deterministic=True)
        if len(raw) > MAX_RECORD:
            raise ValueError("record exceeds Wendy Data packet budget")
        ref = {"device": self.device, "app": self.app, "service": self.service, "stream": stream,
               "record_id": identity, "sha256": hashlib.sha256(payload).hexdigest()}
        identifier(stream, "stream")
        if "/" in stream or ":" in stream:
            raise ValueError("stream must be a socket name")
        # Exactly the same serialized envelope on an uncertain retry.
        for attempt in range(2):
            try:
                with socket.socket(socket.AF_UNIX, socket.SOCK_SEQPACKET) as conn:
                    conn.settimeout(5.)
                    conn.connect(str(self.directory / (stream + ".sock")))
                    if conn.send(raw) != len(raw):
                        raise ConnectionError("incomplete durable record send")
                    response = conn.recv(8192)
                    if not response:
                        raise ConnectionError("missing Wendy Data acknowledgement")
                    ack = self.pb["Ack"].FromString(response)
                    if ack.id != identity:
                        raise ValueError("Wendy Data acknowledgement identity mismatch")
                    if ack.state not in (1, 2):
                        raise ValueError("Wendy Data rejected record: " + ack.error)
                    return ref, payload
            except OSError:
                if attempt:
                    raise
