"""Cameras on the wall: the video nodes the agent gives this app.

An app that holds a `camera` entitlement gets one V4L2 node per camera at the
camera's own device path. With "format": "native" a node carries the camera's
own frames; for a camera on a paired board those are whole JPEG pictures
(pixel format MJPG), each buffer stamped with its capture time. This module
finds the nodes, keeps the ones that deliver MJPG, reads each in its own
thread and keeps the latest picture of each.

Nothing here knows which cameras exist or what they are called: nodes are
found by listing the device directory, and a camera's name is the card name
its node reports.

Standard library only: the nodes are read with ioctl and mmap. The ioctl
numbers and structure layouts are those of 64-bit Linux, where the app runs;
on any other machine there are no nodes and the source stays empty.
"""

from __future__ import annotations

import collections
import logging
import os
import re
import struct
import threading
import time

log = logging.getLogger("thermalwall.camera")

# --------------------------------------------------------------------------
# JPEG: where a picture ends, and how large it is

SOI = b"\xff\xd8"
EOI = b"\xff\xd9"


def _walk(data):
    """Yield (marker, segment start, segment end) for each marker segment of
    a JPEG, the entropy-coded data after a start-of-scan skipped. Stops after
    the end-of-image marker, or when the bytes stop making sense."""
    if data[:2] != SOI:
        return
    size = len(data)
    pos = 2
    while pos + 1 < size:
        if data[pos] != 0xFF:
            return
        while pos < size and data[pos] == 0xFF:  # fill bytes before a marker
            pos += 1
        if pos >= size:
            return
        marker = data[pos]
        pos += 1
        if marker == 0xD9:
            yield marker, pos, pos
            return
        if marker == 0x01 or 0xD0 <= marker <= 0xD7:  # markers without a length
            continue
        if pos + 2 > size:
            return
        length = (data[pos] << 8) | data[pos + 1]
        if length < 2 or pos + length > size:
            return
        yield marker, pos + 2, pos + length
        pos += length
        if marker == 0xDA:
            # Scan data runs to the next marker that is neither a stuffed
            # zero (FF 00) nor a restart marker (FF D0..D7).
            while True:
                pos = data.find(b"\xff", pos)
                if pos < 0 or pos + 1 >= size:
                    return
                following = data[pos + 1]
                if following == 0x00 or 0xD0 <= following <= 0xD7:
                    pos += 2
                elif following == 0xFF:
                    pos += 1
                else:
                    break


def jpeg_length(data):
    """The length of the JPEG at the start of data, by its own markers; None
    when data does not hold a whole JPEG."""
    for marker, _, end in _walk(data):
        if marker == 0xD9:
            return end
    return None


def jpeg_size(data):
    """(width, height) from the JPEG's frame header, or None."""
    for marker, start, end in _walk(data):
        if 0xC0 <= marker <= 0xCF and marker not in (0xC4, 0xC8, 0xCC) and end - start >= 5:
            height, width = struct.unpack_from(">HH", data, start + 1)
            return width, height
    return None


def extract_jpeg(data):
    """The JPEG a buffer holds, without what follows it; None when there is none.

    A node may report a compressed frame's size as the buffer's declared
    maximum rather than the picture's length, so the end is found in the
    picture itself: by walking its markers, and failing that at the last
    end-of-image marker in the buffer.
    """
    if data[:2] != SOI:
        return None
    length = jpeg_length(data)
    if length is None:
        last = data.rfind(EOI)
        if last < 2:
            return None
        length = last + 2
    return bytes(data[:length])


# --------------------------------------------------------------------------
# V4L2: which nodes are cameras this wall can show

CAP_VIDEO_CAPTURE = 0x00000001
CAP_STREAMING = 0x04000000
CAP_DEVICE_CAPS = 0x80000000
WANTED_FORMAT = "MJPG"
NODE_NAME = re.compile(r"^video(\d+)$")


def video_nodes(names):
    """The video node names among a directory's entries, in number order."""
    found = [(int(match.group(1)), name) for name in names for match in [NODE_NAME.match(name)] if match]
    return [name for _, name in sorted(found)]


def parse_capability(raw) -> dict:
    """struct v4l2_capability: the names a node reports and what it can do."""
    driver, card, bus, _version, capabilities, device_caps = struct.unpack_from("16s32s32sIII", raw)

    def text(field):
        return field.split(b"\x00", 1)[0].decode("utf-8", "replace").strip()

    # device_caps describes this node; capabilities the whole device.
    return {
        "driver": text(driver),
        "card": text(card),
        "bus": text(bus),
        "capabilities": device_caps if capabilities & CAP_DEVICE_CAPS else capabilities,
    }


def parse_format(raw):
    """struct v4l2_format of a capture node: (width, height, pixel format)."""
    width, height, fourcc = struct.unpack_from("II4s", raw, 8)
    return width, height, fourcc.decode("ascii", "replace").strip("\x00 ")


def why_skipped(capabilities, pixel_format):
    """Why a node is not a camera this wall shows; None when it is one."""
    if not capabilities & CAP_VIDEO_CAPTURE:
        return "not a capture device"
    if not capabilities & CAP_STREAMING:
        return "a capture device that cannot stream"
    if pixel_format != WANTED_FORMAT:
        return f"pixel format {pixel_format or 'unknown'}, not {WANTED_FORMAT}"
    return None


def camera_id(card, node_name, taken):
    """A camera's id: its card name made safe for a URL. Two nodes that report
    the same name, or none, are told apart by their node."""
    slug = re.sub(r"[^A-Za-z0-9]+", "-", card).strip("-")
    candidate = "cam-" + slug if slug else "cam-" + node_name
    if candidate in taken:
        candidate += "-" + node_name
    return candidate


def capture_time(seconds, microseconds, wall_now, monotonic_now):
    """A buffer's timestamp as Unix seconds, and where that time comes from.

    V4L2 stamps buffers on the monotonic clock unless the writer says
    otherwise; a value the size of a Unix time is taken as one. A stamp that
    lands in the future or absurdly far back is not believed: the time the
    frame arrived is used instead, and said to be that.
    """
    stamp = seconds + microseconds / 1e6
    if stamp <= 0:
        return wall_now, "arrival"
    candidate = stamp if stamp > 1e9 else wall_now - (monotonic_now - stamp)
    if candidate > wall_now + 2.0 or candidate < wall_now - 3600.0:
        return wall_now, "arrival"
    return candidate, "frame"


# --------------------------------------------------------------------------
# The latest picture of every camera


class CameraView:
    """One camera at one moment, without its picture."""

    __slots__ = ("id", "node", "default_name", "width", "height", "simulated", "frames", "fps", "capture_time",
                 "capture_clock", "quiet", "stale", "problem")  # fmt: skip


class _Camera:
    def __init__(self, camera_id, node, default_name, width, height, simulated, now):
        self.id = camera_id
        self.node = node
        self.default_name = default_name
        self.width = width
        self.height = height
        self.simulated = simulated
        self.jpeg = None
        self.capture_time = None
        self.capture_clock = None
        self.frames = 0
        self.arrivals = collections.deque()
        self.first_seen = now
        self.last_frame = None
        self.problem = None


class CameraHub:
    """Thread-safe store of the cameras the source currently reads."""

    def __init__(self, stale_after=3.0, rate_window=5.0, clock=time.monotonic):
        self.stale_after = float(stale_after)
        self.rate_window = float(rate_window)
        self._clock = clock
        self._lock = threading.Lock()
        self._cameras = {}

    def announce(self, camera_id, node, default_name, width, height, simulated=False) -> None:
        """A camera exists; it may not have delivered a picture yet."""
        with self._lock:
            camera = self._cameras.get(camera_id)
            if camera is None:
                self._cameras[camera_id] = _Camera(camera_id, node, default_name, width, height, simulated, self._clock())
            else:
                camera.node, camera.default_name, camera.width, camera.height = node, default_name, width, height

    def remove(self, camera_id) -> None:
        with self._lock:
            self._cameras.pop(camera_id, None)

    def frame(self, camera_id, jpeg, captured, clock_kind) -> None:
        """A new picture of a camera, with its capture time in Unix seconds."""
        now = self._clock()
        with self._lock:
            camera = self._cameras.get(camera_id)
            if camera is None:
                return
            camera.jpeg = jpeg
            camera.capture_time = captured
            camera.capture_clock = clock_kind
            camera.frames += 1
            camera.last_frame = now
            camera.problem = None
            camera.arrivals.append(now)
            while camera.arrivals and camera.arrivals[0] < now - self.rate_window:
                camera.arrivals.popleft()

    def problem(self, camera_id, text) -> None:
        with self._lock:
            camera = self._cameras.get(camera_id)
            if camera is not None:
                camera.problem = text

    def ids(self):
        with self._lock:
            return set(self._cameras)

    def is_simulated(self, camera_id) -> bool:
        with self._lock:
            camera = self._cameras.get(camera_id)
            return bool(camera and camera.simulated)

    def default_name(self, camera_id):
        with self._lock:
            camera = self._cameras.get(camera_id)
            return camera.default_name if camera else None

    def latest(self, camera_id):
        """(JPEG bytes, capture time) of a camera's latest picture; None for a
        camera that is not here, (None, None) for one without a picture yet."""
        with self._lock:
            camera = self._cameras.get(camera_id)
            if camera is None:
                return None
            return camera.jpeg, camera.capture_time

    def snapshot(self):
        now = self._clock()
        views = []
        with self._lock:
            for camera in self._cameras.values():
                view = CameraView()
                view.id = camera.id
                view.node = camera.node
                view.default_name = camera.default_name
                view.width = camera.width
                view.height = camera.height
                view.simulated = camera.simulated
                view.frames = camera.frames
                view.capture_time = camera.capture_time
                view.capture_clock = camera.capture_clock
                view.problem = camera.problem
                # Seconds since the last picture, or since the camera appeared.
                view.quiet = max(0.0, now - (camera.last_frame if camera.last_frame is not None else camera.first_seen))
                view.stale = view.quiet > self.stale_after
                recent = [t for t in camera.arrivals if t >= now - self.rate_window]
                if view.stale or len(recent) < 2 or recent[-1] <= recent[0]:
                    view.fps = 0.0
                else:
                    view.fps = (len(recent) - 1) / (recent[-1] - recent[0])
                views.append(view)
        views.sort(key=lambda view: view.id)
        return views


# --------------------------------------------------------------------------
# Reading a node (64-bit Linux)

_BUF_TYPE_CAPTURE = 1
_MEMORY_MMAP = 1
_QUERYCAP = 0x80685600
_G_FMT = 0xC0D05604
_REQBUFS = 0xC0145608
_QUERYBUF = 0xC0585609
_QBUF = 0xC058560F
_DQBUF = 0xC0585611
_STREAMON = 0x40045612
_STREAMOFF = 0x40045613
_BUFFERS = 4


class V4l2Device:
    """One video node, read with ioctl and mmap."""

    def __init__(self, path):
        self.path = path
        self._fd = None
        self._maps = []

    def open(self) -> None:
        self._fd = os.open(self.path, os.O_RDWR | os.O_NONBLOCK)

    def describe(self) -> dict:
        """The node's names and capabilities, and its format when it is a
        capture device."""
        import fcntl

        raw = bytearray(104)
        fcntl.ioctl(self._fd, _QUERYCAP, raw)
        described = parse_capability(raw)
        described.update(width=0, height=0, pixel_format="")
        if described["capabilities"] & CAP_VIDEO_CAPTURE:
            fmt = bytearray(208)
            struct.pack_into("I", fmt, 0, _BUF_TYPE_CAPTURE)
            fcntl.ioctl(self._fd, _G_FMT, fmt)
            described["width"], described["height"], described["pixel_format"] = parse_format(fmt)
        return described

    @staticmethod
    def _buffer(index=0):
        raw = bytearray(88)
        struct.pack_into("II", raw, 0, index, _BUF_TYPE_CAPTURE)
        struct.pack_into("I", raw, 60, _MEMORY_MMAP)
        return raw

    def start(self) -> None:
        import fcntl
        import mmap

        request = bytearray(20)
        struct.pack_into("III", request, 0, _BUFFERS, _BUF_TYPE_CAPTURE, _MEMORY_MMAP)
        fcntl.ioctl(self._fd, _REQBUFS, request)
        for index in range(struct.unpack_from("I", request, 0)[0]):
            raw = self._buffer(index)
            fcntl.ioctl(self._fd, _QUERYBUF, raw)
            offset, length = struct.unpack_from("I", raw, 64)[0], struct.unpack_from("I", raw, 72)[0]
            self._maps.append(mmap.mmap(self._fd, length, mmap.MAP_SHARED, mmap.PROT_READ, offset=offset))
            fcntl.ioctl(self._fd, _QBUF, raw)
        fcntl.ioctl(self._fd, _STREAMON, struct.pack("i", _BUF_TYPE_CAPTURE))

    def read(self, timeout):
        """One buffer as (bytes, seconds, microseconds), or None when no frame
        came within timeout seconds."""
        import fcntl
        import select

        if not select.select([self._fd], [], [], timeout)[0]:
            return None
        raw = self._buffer()
        try:
            fcntl.ioctl(self._fd, _DQBUF, raw)
        except BlockingIOError:
            return None  # readable, but no buffer after all: the same as no frame
        index, used = struct.unpack_from("I", raw, 0)[0], struct.unpack_from("I", raw, 8)[0]
        seconds, microseconds = struct.unpack_from("qq", raw, 24)
        if index >= len(self._maps):
            raise OSError(f"the node returned buffer {index}, which was never mapped")
        data = bytes(self._maps[index][: min(used, len(self._maps[index]))])
        fcntl.ioctl(self._fd, _QBUF, raw)
        return data, seconds, microseconds

    def close(self) -> None:
        """Stop streaming, unmap the buffers and close the node; never raises."""
        if self._fd is not None and self._maps:
            try:
                import fcntl

                fcntl.ioctl(self._fd, _STREAMOFF, struct.pack("i", _BUF_TYPE_CAPTURE))
            except OSError:
                pass
        for mapped in self._maps:
            try:
                mapped.close()
            except (ValueError, OSError):
                pass
        self._maps = []
        if self._fd is not None:
            try:
                os.close(self._fd)
            except OSError:
                pass
            self._fd = None


# --------------------------------------------------------------------------
# One node's reader, and the source that finds the nodes

RETRY_SECONDS = 2.0  # after an error, before the node is opened again
RECHECK_SECONDS = 10.0  # a skipped node is looked at again: it may be made anew
READ_TIMEOUT_SECONDS = 1.0


class CameraWorker:
    """Reads one node. cycle() does one step and never raises; it returns how
    long to wait before the next one."""

    def __init__(self, path, hub, device_factory=V4l2Device, taken=None, wall_clock=time.time, clock=time.monotonic):
        self.path = path
        self.camera_id = None
        self._hub = hub
        self._factory = device_factory
        self._taken = taken if taken is not None else set()
        self._wall_clock = wall_clock
        self._clock = clock
        self._device = None
        self._said = None

    def _say(self, state, message, level=logging.INFO) -> None:
        """Log once for each change of state, not once for each frame."""
        if self._said != (state, message):
            self._said = (state, message)
            log.log(level, "%s: %s", self.path, message)

    def _open(self):
        """Open and judge the node. Returns the reason it is skipped, or None."""
        device = self._factory(self.path)
        try:
            device.open()
            described = device.describe()
            reason = why_skipped(described["capabilities"], described["pixel_format"])
            if reason is None:
                device.start()
        except Exception:
            device.close()
            raise
        if reason is not None:
            device.close()
            return reason
        self._device = device
        if self.camera_id is None:
            self.camera_id = camera_id(described["card"], os.path.basename(self.path), self._taken)
            self._taken.add(self.camera_id)
        name = described["card"] or self.path
        self._hub.announce(self.camera_id, self.path, name, described["width"], described["height"])
        self._say("open", f"camera {name!r}, {described['width']}x{described['height']} {described['pixel_format']}, waiting for frames")
        return None

    def cycle(self) -> float:
        if self._device is None:
            try:
                reason = self._open()
            except Exception as exc:
                self._trouble(f"cannot be opened: {exc}")
                return RETRY_SECONDS
            if reason is not None:
                self._say("skipped", f"skipped: {reason}")
                return RECHECK_SECONDS
        try:
            got = self._device.read(READ_TIMEOUT_SECONDS)
        except Exception as exc:
            self._trouble(f"cannot be read: {exc}")
            return RETRY_SECONDS
        if got is None:
            return 0.0  # no frame yet; the hub marks the camera stale by itself
        data, seconds, microseconds = got
        jpeg = extract_jpeg(data)
        if jpeg is None:
            self._hub.problem(self.camera_id, "its frames are not JPEG pictures")
            self._say("not-jpeg", "a frame is not a JPEG picture; waiting for one that is", logging.WARNING)
            return 0.0
        captured, clock_kind = capture_time(seconds, microseconds, self._wall_clock(), self._clock())
        self._hub.frame(self.camera_id, jpeg, captured, clock_kind)
        self._say("streaming", "delivering frames")
        return 0.0

    def _trouble(self, message) -> None:
        self._close_device()
        if self.camera_id is not None:
            self._hub.problem(self.camera_id, message)
        self._say("trouble", message, logging.WARNING)

    def _close_device(self) -> None:
        if self._device is not None:
            self._device.close()
            self._device = None

    def close(self) -> None:
        """The node is gone: stop reading it and take its camera off the wall."""
        self._close_device()
        if self.camera_id is not None:
            self._hub.remove(self.camera_id)
            self._taken.discard(self.camera_id)
        self._say("gone", "node is gone")


class CameraSource:
    """Finds the video nodes, reads each in its own thread, and drops and
    finds them again as they go and come."""

    simulated = False

    def __init__(self, hub, directory="/dev", rescan_seconds=3.0, device_factory=V4l2Device, lister=os.listdir):
        self._hub = hub
        self._directory = directory
        self._rescan_seconds = float(rescan_seconds)
        self._factory = device_factory
        self._lister = lister
        self._taken = set()
        self._workers = {}  # node path -> (worker, stop event, thread or None)
        self._stop = threading.Event()
        self._thread = None
        self._listed = None

    def scan(self, threads=True):
        """Start a worker for each new node, stop the worker of each node
        that is gone. Returns the workers started."""
        try:
            names = video_nodes(self._lister(self._directory))
        except OSError as exc:
            names = []
            if self._listed != str(exc):
                self._listed = str(exc)
                log.warning("cannot list %s for video nodes: %s", self._directory, exc)
        paths = [os.path.join(self._directory, name) for name in names]
        for path in [p for p in self._workers if p not in paths]:
            worker, stop, thread = self._workers.pop(path)
            stop.set()
            if thread is None:
                worker.close()  # with a thread, the thread closes it when it stops
        started = []
        for path in paths:
            if path in self._workers:
                continue
            worker = CameraWorker(path, self._hub, self._factory, self._taken)
            stop = threading.Event()
            thread = None
            if threads:
                thread = threading.Thread(target=self._read, args=(worker, stop), name="camera-" + os.path.basename(path), daemon=True)
                thread.start()
            self._workers[path] = (worker, stop, thread)
            started.append(worker)
        return started

    @staticmethod
    def _read(worker, stop) -> None:
        while not stop.is_set():
            try:
                wait = worker.cycle()
            except Exception:  # a bug here must not take the app down
                log.exception("%s: reading failed", worker.path)
                wait = RETRY_SECONDS
            if wait:
                stop.wait(wait)
        worker.close()

    def start(self) -> None:
        self._thread = threading.Thread(target=self._run, name="camera-source", daemon=True)
        self._thread.start()

    def _run(self) -> None:
        while not self._stop.is_set():
            try:
                self.scan()
            except Exception:
                log.exception("looking for camera nodes failed")
            self._stop.wait(self._rescan_seconds)

    def stop(self) -> None:
        self._stop.set()
        for _, stop, _ in self._workers.values():
            stop.set()


class SimCameraSource:
    """One simulated camera, for rehearsing the layout without a device.

    It has no picture: the app ships no image files. It reports frames at a
    steady rate, so the tile's numbers behave as a camera's do, and the page
    draws a picture of its own for it, tagged simulated.
    """

    simulated = True
    CAMERA_ID = "cam-sim-1"
    NAME = "sim_1:camera"  # shaped like a board camera's card name, <pairing>:camera
    WIDTH, HEIGHT = 320, 240

    def __init__(self, hub, rate_hz=5.0, wall_clock=time.time):
        self._hub = hub
        self._interval = 1.0 / max(0.5, float(rate_hz))
        self._wall_clock = wall_clock
        self._stop = threading.Event()
        self._thread = None

    def load(self) -> None:
        self._hub.announce(self.CAMERA_ID, "simulated", self.NAME, self.WIDTH, self.HEIGHT, simulated=True)

    def publish_once(self) -> None:
        """One simulated frame: a capture time and a count, no picture."""
        self._hub.frame(self.CAMERA_ID, None, self._wall_clock(), "frame")

    def start(self) -> None:
        self.load()
        self._thread = threading.Thread(target=self._run, name="sim-camera", daemon=True)
        self._thread.start()

    def _run(self) -> None:
        while not self._stop.is_set():
            self.publish_once()
            self._stop.wait(self._interval)

    def stop(self) -> None:
        self._stop.set()
