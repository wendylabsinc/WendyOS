"""Decoding of the three ROS 2 messages a thermal episode holds.

ROS 2 serializes messages as CDR: a four-byte encapsulation header that
names the byte order, then the fields in order, each aligned to its own size
counted from the end of that header. The layouts below are the message
definitions the agent records beside the data
(go/internal/agent/ros2sensor/msgdefs) and writes with
go/internal/agent/ros2sensor/message.go and timing.go.
"""

from __future__ import annotations

import struct

IMAGE = "sensor_msgs/msg/Image"
TEMPERATURE = "sensor_msgs/msg/Temperature"
DIAGNOSTIC_ARRAY = "diagnostic_msgs/msg/DiagnosticArray"


class CdrError(Exception):
    """The bytes are not the message they are said to be."""


class _Reader:
    def __init__(self, payload):
        if len(payload) < 4:
            raise CdrError("the message is shorter than its encapsulation header")
        representation = (payload[0] << 8) | payload[1]
        if representation == 0x0001:
            self._order = "<"
        elif representation == 0x0000:
            self._order = ">"
        else:
            raise CdrError(f"unsupported CDR representation {representation:#06x}")
        self._data = payload
        self._pos = 4

    def _take(self, size, align):
        offset = (self._pos - 4) % align
        if offset:
            self._pos += align - offset
        if self._pos + size > len(self._data):
            raise CdrError("the message ends before its last field")
        self._pos += size
        return self._pos - size

    def u8(self):
        return self._data[self._take(1, 1)]

    def i32(self):
        return struct.unpack_from(self._order + "i", self._data, self._take(4, 4))[0]

    def u32(self):
        return struct.unpack_from(self._order + "I", self._data, self._take(4, 4))[0]

    def f64(self):
        return struct.unpack_from(self._order + "d", self._data, self._take(8, 8))[0]

    def string(self):
        length = self.u32()  # counts the terminating zero byte
        at = self._take(length, 1)
        return bytes(self._data[at : at + max(0, length - 1)]).decode("utf-8", "replace")

    def octets(self):
        length = self.u32()
        at = self._take(length, 1)
        return bytes(self._data[at : at + length])

    def header(self):
        """std_msgs/Header: the stamp in nanoseconds, and the frame id."""
        seconds = self.i32()
        nanoseconds = self.u32()
        return seconds * 1_000_000_000 + nanoseconds, self.string()


def decode_image(payload) -> dict:
    reader = _Reader(payload)
    stamp, frame_id = reader.header()
    height = reader.u32()
    width = reader.u32()
    encoding = reader.string()
    is_bigendian = reader.u8() != 0
    step = reader.u32()
    return {
        "stamp_nanos": stamp,
        "frame_id": frame_id,
        "height": height,
        "width": width,
        "encoding": encoding,
        "is_bigendian": is_bigendian,
        "step": step,
        "data": reader.octets(),
    }


def decode_temperature(payload) -> dict:
    reader = _Reader(payload)
    stamp, frame_id = reader.header()
    temperature = reader.f64()
    return {"stamp_nanos": stamp, "frame_id": frame_id, "temperature": temperature, "variance": reader.f64()}


def decode_diagnostic_array(payload) -> dict:
    reader = _Reader(payload)
    stamp, frame_id = reader.header()
    statuses = []
    for _ in range(reader.u32()):
        level = reader.u8()
        name = reader.string()
        message = reader.string()
        hardware_id = reader.string()
        values = {}
        for _ in range(reader.u32()):
            key = reader.string()
            values[key] = reader.string()
        statuses.append({"level": level, "name": name, "message": message, "hardware_id": hardware_id, "values": values})
    return {"stamp_nanos": stamp, "frame_id": frame_id, "status": statuses}
