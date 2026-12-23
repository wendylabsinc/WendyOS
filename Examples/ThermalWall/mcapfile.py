"""A reader for the MCAP files the Wendy agent writes into an episode.

Standard library only. It reads what the agent's sensor recorder produces
(go/internal/agent/services/data_sensor_ros2_adapter.go): records in the data
section, with messages inside uncompressed chunks. A chunk that is compressed
is not guessed at: UnsupportedCompression names the compression and the
caller says so.

Record layout, from the MCAP specification: a file is the magic, then records
of one opcode byte, a 64-bit little-endian length and that many bytes, then
the magic again. The summary section after Data End repeats schemas and
channels and is not needed here.
"""

from __future__ import annotations

import struct
import zlib

MAGIC = b"\x89MCAP0\r\n"

OP_HEADER = 0x01
OP_FOOTER = 0x02
OP_SCHEMA = 0x03
OP_CHANNEL = 0x04
OP_MESSAGE = 0x05
OP_CHUNK = 0x06
OP_DATA_END = 0x0F


class McapError(Exception):
    """The file is not an MCAP file this reader can use."""


class UnsupportedCompression(McapError):
    def __init__(self, name: str):
        super().__init__(f"unsupported compression {name}")
        self.name = name


class Channel:
    __slots__ = ("id", "topic", "message_encoding", "schema_name", "schema_encoding")

    def __init__(self, channel_id, topic, message_encoding, schema_name, schema_encoding):
        self.id = channel_id
        self.topic = topic
        self.message_encoding = message_encoding
        self.schema_name = schema_name
        self.schema_encoding = schema_encoding


class Message:
    """One message. Times are nanoseconds since the Unix epoch.

    For the agent's sensor recordings publish_time is when the reading was
    taken, moved onto the device's clock, and log_time is when it arrived.
    """

    __slots__ = ("channel", "sequence", "log_time", "publish_time", "data")

    def __init__(self, channel, sequence, log_time, publish_time, data):
        self.channel = channel
        self.sequence = sequence
        self.log_time = log_time
        self.publish_time = publish_time
        self.data = data


class Recording:
    """Everything read from one file."""

    def __init__(self):
        self.profile = ""
        self.library = ""
        self.channels = {}  # id -> Channel
        self.messages = []
        # True when the file ends before its Data End record: an agent that
        # stopped without closing the file. What was read is still good.
        self.truncated = False


class _Reader:
    def __init__(self, data, start=0, end=None):
        self.data = data
        self.pos = start
        self.end = len(data) if end is None else end

    def need(self, count):
        if self.pos + count > self.end:
            raise EOFError
        self.pos += count
        return self.pos - count

    def u16(self):
        return struct.unpack_from("<H", self.data, self.need(2))[0]

    def u32(self):
        return struct.unpack_from("<I", self.data, self.need(4))[0]

    def u64(self):
        return struct.unpack_from("<Q", self.data, self.need(8))[0]

    def take(self, count):
        at = self.need(count)
        return self.data[at : at + count]

    def string(self):
        return bytes(self.take(self.u32())).decode("utf-8", "replace")


def _records(data, start, end):
    """Yield (opcode, start, end) of each whole record in data[start:end]."""
    pos = start
    while pos < end:
        if pos + 9 > end:
            raise EOFError
        opcode = data[pos]
        (length,) = struct.unpack_from("<Q", data, pos + 1)
        body = pos + 9
        if body + length > end:
            raise EOFError
        yield opcode, body, body + length
        pos = body + length


def read(source) -> Recording:
    """Read a recording from a path or from bytes.

    Raises McapError for something that is not MCAP, UnsupportedCompression
    for a compressed chunk. A file cut short is returned with truncated set.
    """
    if isinstance(source, (bytes, bytearray, memoryview)):
        data = bytes(source)
    else:
        with open(source, "rb") as handle:
            data = handle.read()
    if data[: len(MAGIC)] != MAGIC:
        raise McapError("not an MCAP file")

    recording = Recording()
    schemas = {}  # id -> (name, encoding)

    def handle(opcode, start, end, in_chunk):
        reader = _Reader(data if not in_chunk else in_chunk, start, end)
        if opcode == OP_HEADER:
            recording.profile = reader.string()
            recording.library = reader.string()
        elif opcode == OP_SCHEMA:
            schema_id = reader.u16()
            name = reader.string()
            schemas[schema_id] = (name, reader.string())
        elif opcode == OP_CHANNEL:
            channel_id = reader.u16()
            schema_id = reader.u16()
            topic = reader.string()
            encoding = reader.string()
            name, schema_encoding = schemas.get(schema_id, ("", ""))
            recording.channels[channel_id] = Channel(channel_id, topic, encoding, name, schema_encoding)
        elif opcode == OP_MESSAGE:
            channel_id = reader.u16()
            sequence = reader.u32()
            log_time = reader.u64()
            publish_time = reader.u64()
            channel = recording.channels.get(channel_id)
            if channel is None:
                raise McapError(f"a message names channel {channel_id}, which the file never declares")
            payload = bytes(reader.data[reader.pos : reader.end])
            recording.messages.append(Message(channel, sequence, log_time, publish_time, payload))

    try:
        for opcode, start, end in _records(data, len(MAGIC), len(data)):
            if opcode in (OP_DATA_END, OP_FOOTER):
                return recording
            if opcode != OP_CHUNK:
                handle(opcode, start, end, None)
                continue
            reader = _Reader(data, start, end)
            reader.u64()  # message_start_time
            reader.u64()  # message_end_time
            uncompressed_size = reader.u64()
            uncompressed_crc = reader.u32()
            compression = reader.string()
            size = reader.u64()
            records = reader.take(size)
            if compression != "":
                raise UnsupportedCompression(compression)
            if len(records) != uncompressed_size:
                raise McapError("a chunk does not hold the size it declares")
            if uncompressed_crc and zlib.crc32(records) != uncompressed_crc:
                raise McapError("a chunk fails its checksum")
            for inner_opcode, inner_start, inner_end in _records(records, 0, len(records)):
                handle(inner_opcode, inner_start, inner_end, records)
    except EOFError:
        pass
    recording.truncated = True
    return recording
