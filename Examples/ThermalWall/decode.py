"""The decode table: how the pixels of a thermal image become degrees Celsius.

This is the only place in the app that knows anything about a particular
sensor or image format. Everything else works on grids of degrees Celsius.

A format that is not in the table is never guessed at: the caller gets
UnsupportedEncoding and the dashboard says "unsupported format <encoding>".
"""

from __future__ import annotations

import array
import math
import sys
from dataclasses import dataclass


@dataclass(frozen=True)
class PixelFormat:
    """One row of the decode table."""

    # Type code of the standard library `array` module for one pixel.
    typecode: str
    bytes_per_pixel: int
    # How much a pixel value rises for one degree Celsius.
    units_per_celsius: float


DECODE_TABLE = {
    # The Wendy agent publishes a thermal grid as signed 16-bit pixels holding
    # degrees Celsius times 50: schemaThermalGrid and its Grid row
    # (PerDegreeCelsius: 50) in go/internal/agent/ros2sensor/message.go, and
    # encodeGrid in the same file, which writes the encoding "16SC1".
    "16SC1": PixelFormat(typecode="h", bytes_per_pixel=2, units_per_celsius=50.0),
    # A 32-bit float image is taken to hold degrees Celsius as they are.
    "32FC1": PixelFormat(typecode="f", bytes_per_pixel=4, units_per_celsius=1.0),
}

# Encodings of a picture meant for the eye (a rendered preview), not a
# temperature reading. A sensor that also has a temperature topic hides its
# picture topic instead of showing an error tile for it.
PICTURE_ENCODINGS = frozenset({"rgb8", "bgr8", "rgba8", "bgra8"})


class UnsupportedEncoding(Exception):
    """The image encoding has no row in the decode table."""

    def __init__(self, encoding: str):
        super().__init__(f"unsupported format {encoding}")
        self.encoding = encoding


class MalformedFrame(Exception):
    """The image does not hold the bytes its own header promises."""


def is_picture(encoding: str) -> bool:
    return encoding in PICTURE_ENCODINGS


def decode_image(encoding, width, height, step, is_bigendian, data):
    """Return the image as a flat, row-major list of degrees Celsius.

    A pixel that is not a finite number becomes None. Raises
    UnsupportedEncoding for a format outside the decode table and
    MalformedFrame when the sizes do not add up.
    """
    fmt = DECODE_TABLE.get(encoding)
    if fmt is None:
        raise UnsupportedEncoding(encoding)
    width, height, step = int(width), int(height), int(step)
    if width <= 0 or height <= 0:
        raise MalformedFrame(f"image is {width}x{height}")
    row_bytes = width * fmt.bytes_per_pixel
    if step == 0:
        step = row_bytes
    if step < row_bytes:
        raise MalformedFrame(f"row step {step} is smaller than {width} pixels of {fmt.bytes_per_pixel} bytes")
    data = bytes(data)
    needed = step * (height - 1) + row_bytes
    if len(data) < needed:
        raise MalformedFrame(f"image holds {len(data)} bytes, {width}x{height} {encoding} needs {needed}")

    if step == row_bytes:
        packed = data[: row_bytes * height]
    else:
        # Rows are padded: keep the pixels and drop the padding.
        packed = b"".join(data[row * step : row * step + row_bytes] for row in range(height))

    pixels = array.array(fmt.typecode)
    if pixels.itemsize != fmt.bytes_per_pixel:
        raise MalformedFrame(f"this platform stores '{fmt.typecode}' in {pixels.itemsize} bytes")
    pixels.frombytes(packed)
    if bool(is_bigendian) != (sys.byteorder == "big"):
        pixels.byteswap()

    scale = fmt.units_per_celsius
    values = []
    for raw in pixels:
        celsius = raw / scale
        values.append(celsius if math.isfinite(celsius) else None)
    return values


def grid_stats(values, width):
    """Minimum, maximum, average and hottest pixel of a flat grid.

    Returns None when the grid has no finite value at all.
    """
    low = high = None
    total = 0.0
    count = 0
    hot_index = 0
    for index, value in enumerate(values):
        if value is None:
            continue
        if low is None or value < low:
            low = value
        if high is None or value > high:
            high = value
            hot_index = index
        total += value
        count += 1
    if count == 0:
        return None
    return {
        "min": low,
        "max": high,
        "average": total / count,
        "hot": (hot_index % width, hot_index // width),
    }
