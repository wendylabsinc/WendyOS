"""Read original MJPEG packets and their capture stamps from a Wendy shared camera node."""
import fcntl
import hashlib
import mmap
import os
from pathlib import Path
import re
import select
import stat
import struct
import time


# V4L2 single-planar capture ABI on 64-bit Linux. The payload begins at offset
# 8 in v4l2_format, and the 64-bit struct v4l2_buffer is 88 bytes.
QUERYCAP, GET_FORMAT = 0x80685600, 0xC0D05604
REQUEST_BUFFERS, QUERY_BUFFER = 0xC0145608, 0xC0585609
QUEUE_BUFFER, DEQUEUE_BUFFER = 0xC058560F, 0xC0585611
STREAM_ON, STREAM_OFF = 0x40045612, 0x40045613
CAPTURE, MEMORY_MMAP = 1, 1
MAX_JPEG = 2 << 20


def selected_share(capabilities, source, app_id):
    rows = [r for r in capabilities if r.get("properties", {}).get("stable_id") == source]
    if len(rows) != 1 or not app_id:
        raise ValueError("Selected camera has no identified native share")
    row = rows[0]
    props, path = row["properties"], row.get("device_path", "")
    mode = re.fullmatch(r"(\d+)x(\d+) MJPG, \d+ fps", props.get("share_mode_native", ""))
    own = re.search(r"(?:^|, )" + re.escape(app_id) + r" \[format native, stamp time\] \(([^)]*)\)",
                    props.get("share_state", ""))
    if (not re.fullmatch(r"/dev/video\d+", path) or not mode or not own
            or own[1].startswith("not sharing")):
        raise ValueError("Selected camera is waiting for its native MJPEG share with capture times")
    return path, (int(mode[1]), int(mode[2]))


def buffer(index=0):
    buf = bytearray(88)
    struct.pack_into("=II", buf, 0, index, CAPTURE)
    struct.pack_into("=I", buf, 60, MEMORY_MMAP)
    return buf


class SharedJPEG:
    def __init__(self):
        self.fd = None
        self.maps = []
        self.streaming = False
        self.last_stamp = 0
        self.last_digest = None

    def open(self, path, camera_name, expected_size):
        if struct.calcsize("P") != 8:
            raise ValueError("Unsupported V4L2 camera ABI")
        self.fd = os.open(path, os.O_RDWR | os.O_NONBLOCK | os.O_CLOEXEC | os.O_NOFOLLOW)
        try:
            node = os.fstat(self.fd)
            host = (Path("/sys/class/video4linux") / Path(path).name / "dev").read_text().strip()
            # A failed bind cover can leave the host's real node in the app.
            if (not stat.S_ISCHR(node.st_mode) or os.major(node.st_rdev) != 81 or
                    host == f"{os.major(node.st_rdev)}:{os.minor(node.st_rdev)}"):
                raise ValueError("Expected the app's shared camera node")
            caps = bytearray(104)
            fcntl.ioctl(self.fd, QUERYCAP, caps)
            driver = caps[:16].split(b"\0")[0]
            card = caps[16:48].split(b"\0")[0]
            if driver != b"v4l2 loopback" or card != camera_name.encode()[:31]:
                raise ValueError("Shared camera node identity changed")
            fmt = bytearray(208)
            struct.pack_into("=I", fmt, 0, CAPTURE)
            fcntl.ioctl(self.fd, GET_FORMAT, fmt)
            if struct.unpack_from("=II", fmt, 8) != expected_size or fmt[16:20] != b"MJPG":
                raise ValueError("Shared camera has a different size or encoding")
            req = bytearray(struct.pack("=IIIII", 3, CAPTURE, MEMORY_MMAP, 0, 0))
            fcntl.ioctl(self.fd, REQUEST_BUFFERS, req)
            count, = struct.unpack_from("=I", req)
            if not 1 <= count <= 8:
                raise ValueError("Unexpected shared camera buffer count")
            for index in range(count):
                buf = buffer(index)
                fcntl.ioctl(self.fd, QUERY_BUFFER, buf)
                offset, = struct.unpack_from("=I", buf, 64)
                size, = struct.unpack_from("=I", buf, 72)
                if not 1 <= size <= 32 << 20:
                    raise ValueError("Unexpected shared camera buffer size")
                self.maps.append(mmap.mmap(self.fd, size, offset=offset))
                fcntl.ioctl(self.fd, QUEUE_BUFFER, buf)
            fcntl.ioctl(self.fd, STREAM_ON, struct.pack("=I", CAPTURE))
            self.streaming = True
        except Exception:
            self.close()
            raise

    def accept(self, buf, jpeg):
        stamp_s, stamp_us = struct.unpack_from("=qq", buf, 24)
        stamp = stamp_s * 1_000_000 + stamp_us
        if stamp <= self.last_stamp or not 0 <= stamp_us < 1_000_000:
            return None
        age = time.monotonic() - stamp / 1_000_000
        if not 0 <= age < 10:
            return None
        if not jpeg.startswith(b"\xff\xd8") or not jpeg.endswith(b"\xff\xd9"):
            return None
        self.last_stamp = stamp
        digest = hashlib.sha256(jpeg).digest()
        if digest == self.last_digest:
            return None
        self.last_digest = digest
        return jpeg, time.time() - age

    def read(self):
        deadline = time.monotonic() + 8
        while time.monotonic() < deadline:
            if not select.select([self.fd], [], [], max(0, deadline - time.monotonic()))[0]:
                break
            latest = None
            for _ in self.maps:
                buf = buffer()
                try:
                    fcntl.ioctl(self.fd, DEQUEUE_BUFFER, buf)
                except BlockingIOError:
                    break
                index, _, size, flags = struct.unpack_from("=IIII", buf)
                if index >= len(self.maps):
                    raise ValueError("Invalid shared camera buffer index")
                try:
                    if not flags & 0x40 and 0 < size <= min(MAX_JPEG, len(self.maps[index])):
                        observed = self.accept(buf, self.maps[index][:size])
                        if observed is not None:
                            latest = observed
                finally:
                    fcntl.ioctl(self.fd, QUEUE_BUFFER, buf)
            if latest is not None:
                return latest
        raise ValueError("Waiting for a new stamped native camera exposure")

    def close(self):
        if self.fd is not None:
            if self.streaming:
                try:
                    fcntl.ioctl(self.fd, STREAM_OFF, struct.pack("=I", CAPTURE))
                except OSError:
                    pass
            for view in self.maps:
                view.close()
            os.close(self.fd)
        self.fd, self.maps, self.streaming = None, [], False
