"""Builds small MCAP files for tests: the record layout of the MCAP
specification, written by hand so the reader is not tested against itself.
The two episode fixtures cover what the agent's own writer produces."""

import struct
import zlib

MAGIC = b"\x89MCAP0\r\n"


def string(text):
    raw = text.encode("utf-8")
    return struct.pack("<I", len(raw)) + raw


def record(opcode, body):
    return bytes([opcode]) + struct.pack("<Q", len(body)) + body


def header(profile="ros2", library="test"):
    return record(0x01, string(profile) + string(library))


def schema(schema_id, name, encoding="ros2msg", data=b"definition"):
    return record(0x03, struct.pack("<H", schema_id) + string(name) + string(encoding) + struct.pack("<I", len(data)) + data)


def channel(channel_id, schema_id, topic, encoding="cdr"):
    return record(0x04, struct.pack("<HH", channel_id, schema_id) + string(topic) + string(encoding) + struct.pack("<I", 0))


def message(channel_id, sequence, log_time, publish_time, data):
    return record(0x05, struct.pack("<HIQQ", channel_id, sequence, log_time, publish_time) + data)


def chunk(records, compression="", crc=None, stored=None):
    stored = records if stored is None else stored
    crc = zlib.crc32(records) if crc is None else crc
    body = struct.pack("<QQQI", 0, 0, len(records), crc) + string(compression) + struct.pack("<Q", len(stored)) + stored
    return record(0x06, body)


def data_end():
    return record(0x0F, struct.pack("<I", 0))


def footer():
    return record(0x02, struct.pack("<QQI", 0, 0, 0))


def file(*records):
    return MAGIC + b"".join(records) + data_end() + footer() + MAGIC


def cdr_header(seconds, nanoseconds, frame_id, order="<"):
    """A CDR encapsulation header followed by a std_msgs/Header."""
    raw = frame_id.encode("utf-8") + b"\x00"
    out = (b"\x00\x01\x00\x00" if order == "<" else b"\x00\x00\x00\x00") + struct.pack(order + "iII", seconds, nanoseconds, len(raw)) + raw
    return out


def pad(payload, align):
    """Pad a CDR payload so its next field is aligned (the first four bytes
    are the encapsulation header and do not count)."""
    return payload + b"\x00" * (-(len(payload) - 4) % align)


def cdr_temperature(celsius, frame_id="sensorlink/porch", order="<", seconds=10, nanoseconds=5):
    return pad(cdr_header(seconds, nanoseconds, frame_id, order), 8) + struct.pack(order + "dd", celsius, 0.0)


def cdr_image(encoding, width, height, data, frame_id="cam", order="<", step=None, bigendian=0):
    raw = encoding.encode("utf-8") + b"\x00"
    out = pad(cdr_header(1, 2, frame_id, order), 4) + struct.pack(order + "III", height, width, len(raw)) + raw
    out += bytes([bigendian])
    out = pad(out, 4) + struct.pack(order + "II", step if step is not None else len(data) // max(1, height), len(data)) + data
    return out
