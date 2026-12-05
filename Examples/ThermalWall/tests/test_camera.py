import contextlib
import io
import json
import logging
import os
import struct
import sys
import tempfile
import unittest
import urllib.error
import urllib.request
from http.server import ThreadingHTTPServer

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))

import app
import moments
import sensors
from sources import camera
from store import Store

EXAMPLE = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
FIXTURES = os.path.join(EXAMPLE, "tests", "fixtures")

CAPTURE = camera.CAP_VIDEO_CAPTURE | camera.CAP_STREAMING


def segment(marker, body):
    return bytes([0xFF, marker]) + struct.pack(">H", len(body) + 2) + body


def small_jpeg(width=640, height=480, scan=b"\x12\x34\xff\x00\x56\xff\xd3\x78"):
    """The structure of a JPEG (not a decodable picture): tables, a frame
    header, and scan data holding a stuffed zero and a restart marker."""
    frame_header = bytes([8]) + struct.pack(">HH", height, width) + bytes([1, 1, 0x11, 0])
    return (
        b"\xff\xd8"
        + segment(0xE0, b"JFIF\x00\x01\x01\x00\x00\x01\x00\x01\x00\x00")
        + segment(0xDB, bytes(65))
        + segment(0xC0, frame_header)
        + segment(0xC4, bytes(20))
        + segment(0xDA, bytes([1, 1, 0, 0, 63, 0]))
        + scan
        + b"\xff\xd9"
    )


class JpegEnd(unittest.TestCase):
    def test_a_whole_picture_is_its_own_length(self):
        picture = small_jpeg()
        self.assertEqual(camera.jpeg_length(picture), len(picture))
        self.assertEqual(camera.extract_jpeg(picture), picture)

    def test_a_buffer_reported_at_its_declared_maximum(self):
        # bytesused says 64 kB; the picture is a fraction of it.
        picture = small_jpeg()
        buffer = picture + bytes(65536 - len(picture))
        self.assertEqual(camera.extract_jpeg(buffer), picture)

    def test_the_tail_of_an_older_longer_frame_is_not_part_of_the_picture(self):
        picture = small_jpeg()
        older = small_jpeg(scan=b"\x11" * 400)
        buffer = picture + older[len(picture) :]  # ends with the older frame's end marker
        self.assertTrue(buffer.endswith(b"\xff\xd9"))
        self.assertEqual(camera.extract_jpeg(buffer), picture)

    def test_a_picture_with_several_scans_and_fill_bytes(self):
        # A progressive picture has more than one scan, and a marker may be
        # preceded by fill bytes; neither ends the picture early.
        one = small_jpeg()
        second_scan = b"\xff" + segment(0xC4, bytes(10)) + segment(0xDA, bytes([1, 1, 0, 1, 5, 0])) + b"\x9a\xff\x00\xbc"
        picture = one[:-2] + second_scan + b"\xff\xd9"
        self.assertEqual(camera.jpeg_length(picture), len(picture))
        self.assertEqual(camera.extract_jpeg(picture + b"\x00" * 300), picture)
        self.assertEqual(camera.jpeg_size(picture), (640, 480))

    def test_when_the_markers_cannot_be_walked_the_last_end_marker_decides(self):
        odd = b"\xff\xd8" + b"\x00\x01 not a marker " + b"\xff\xd9" + b"\x00\x00\xff\xd9" + bytes(40)
        self.assertIsNone(camera.jpeg_length(odd))
        self.assertEqual(camera.extract_jpeg(odd), odd[: odd.rfind(b"\xff\xd9") + 2])

    def test_what_is_not_a_picture(self):
        self.assertIsNone(camera.extract_jpeg(b""))
        self.assertIsNone(camera.extract_jpeg(bytes(1000)))
        self.assertIsNone(camera.extract_jpeg(b"YUYV" * 100 + b"\xff\xd9"))
        self.assertIsNone(camera.extract_jpeg(small_jpeg()[:-2]))  # cut before its end
        self.assertIsNone(camera.jpeg_size(b"\xff\xd8\xff\xd9"))

    def test_size_from_the_frame_header(self):
        self.assertEqual(camera.jpeg_size(small_jpeg(1920, 1080)), (1920, 1080))


class Nodes(unittest.TestCase):
    def test_video_nodes_in_number_order(self):
        names = ["video10", "null", "video2", "video0", "videox", "video1a", "media0", "v4l-subdev0", "video96"]
        self.assertEqual(camera.video_nodes(names), ["video0", "video2", "video10", "video96"])

    def capability(self, card, capabilities, device_caps=0):
        return struct.pack("16s32s32sIII", b"v4l2 loopback", card, b"platform:v4l2loopback-096", 0x060100, capabilities, device_caps) + bytes(12)

    def test_the_names_and_capabilities_a_node_reports(self):
        described = camera.parse_capability(self.capability(b"porch-board:camera", CAPTURE))
        self.assertEqual((described["card"], described["driver"], described["capabilities"]), ("porch-board:camera", "v4l2 loopback", CAPTURE))

    def test_the_nodes_own_capabilities_win_over_the_devices(self):
        whole_device = CAPTURE | 0x2 | camera.CAP_DEVICE_CAPS  # the device can also output; this node only streams output
        described = camera.parse_capability(self.capability(b"x", whole_device, device_caps=0x2 | camera.CAP_STREAMING))
        self.assertEqual(described["capabilities"], 0x2 | camera.CAP_STREAMING)
        self.assertEqual(camera.why_skipped(described["capabilities"], ""), "not a capture device")

    def test_format(self):
        raw = struct.pack("I4xII4s", 1, 640, 480, b"MJPG") + bytes(188)
        self.assertEqual(camera.parse_format(raw), (640, 480, "MJPG"))

    def test_which_nodes_are_kept_and_why_the_others_are_not(self):
        self.assertIsNone(camera.why_skipped(CAPTURE, "MJPG"))
        self.assertEqual(camera.why_skipped(camera.CAP_STREAMING, "MJPG"), "not a capture device")
        self.assertEqual(camera.why_skipped(camera.CAP_VIDEO_CAPTURE, "MJPG"), "a capture device that cannot stream")
        self.assertEqual(camera.why_skipped(CAPTURE, "YUYV"), "pixel format YUYV, not MJPG")
        self.assertEqual(camera.why_skipped(CAPTURE, "H264"), "pixel format H264, not MJPG")
        self.assertEqual(camera.why_skipped(CAPTURE, ""), "pixel format unknown, not MJPG")

    def test_ids_are_the_reported_name_made_safe_for_a_url(self):
        self.assertEqual(camera.camera_id("world-camera-01:camera", "video96", set()), "cam-world-camera-01-camera")
        self.assertEqual(camera.camera_id("HD Pro Webcam C920", "video0", set()), "cam-HD-Pro-Webcam-C920")
        self.assertEqual(camera.camera_id("", "video3", set()), "cam-video3")
        taken = {"cam-porch-camera"}
        self.assertEqual(camera.camera_id("porch:camera", "video97", taken), "cam-porch-camera-video97")
        self.assertRegex(camera.camera_id("café / cam", "video1", set()), app.CAMERA_ID_PATTERN)


class CaptureTime(unittest.TestCase):
    WALL, MONOTONIC = 1_796_300_000.0, 886_754.5

    def test_a_monotonic_stamp_becomes_wall_time(self):
        captured, kind = camera.capture_time(886_754, 250_000, self.WALL, self.MONOTONIC)
        self.assertEqual(kind, "frame")
        self.assertAlmostEqual(captured, self.WALL - 0.25, places=6)

    def test_a_stamp_that_is_already_wall_time(self):
        self.assertEqual(camera.capture_time(1_796_299_999, 500_000, self.WALL, self.MONOTONIC), (self.WALL - 0.5, "frame"))

    def test_a_stamp_that_cannot_be_believed_gives_way_to_arrival(self):
        for seconds, microseconds in ((0, 0), (886_760, 0), (700_000, 0), (1_796_400_000, 0)):
            self.assertEqual(camera.capture_time(seconds, microseconds, self.WALL, self.MONOTONIC), (self.WALL, "arrival"))


class FakeClock:
    def __init__(self, now=500.0):
        self.now = now

    def __call__(self):
        return self.now


class Hub(unittest.TestCase):
    def setUp(self):
        self.clock = FakeClock()
        self.hub = camera.CameraHub(stale_after=3.0, rate_window=5.0, clock=self.clock)
        self.hub.announce("cam-porch-camera", "/dev/video96", "porch:camera", 640, 480)

    def view(self):
        (view,) = self.hub.snapshot()
        return view

    def test_a_camera_without_a_picture_yet(self):
        view = self.view()
        self.assertEqual((view.id, view.node, view.default_name, view.width, view.height), ("cam-porch-camera", "/dev/video96", "porch:camera", 640, 480))
        self.assertEqual((view.frames, view.fps, view.capture_time, view.stale), (0, 0.0, None, False))
        self.assertEqual(self.hub.latest("cam-porch-camera"), (None, None))
        self.clock.now += 3.5  # still nothing: it goes stale like a sensor
        self.assertTrue(self.view().stale)
        self.assertAlmostEqual(self.view().quiet, 3.5)

    def test_frames_per_second_over_the_last_few_seconds(self):
        for index in range(21):  # ten a second for two seconds
            self.hub.frame("cam-porch-camera", b"jpeg%d" % index, 1000.0 + index / 10, "frame")
            self.clock.now += 0.1
        view = self.view()
        self.assertAlmostEqual(view.fps, 10.0, places=3)
        self.assertEqual((view.frames, view.capture_time, view.capture_clock), (21, 1002.0, "frame"))
        self.assertEqual(self.hub.latest("cam-porch-camera"), (b"jpeg20", 1002.0))
        # Slower now: one a second. The figure follows within the window.
        for index in range(6):
            self.clock.now += 1.0
            self.hub.frame("cam-porch-camera", b"x", 2000.0 + index, "frame")
        self.assertAlmostEqual(self.view().fps, 1.0, delta=0.3)

    def test_stale_after_a_few_seconds_without_a_frame(self):
        self.hub.frame("cam-porch-camera", b"a", 1.0, "frame")
        self.clock.now += 0.2
        self.hub.frame("cam-porch-camera", b"b", 1.2, "frame")
        self.clock.now += 2.9
        self.assertFalse(self.view().stale)
        self.clock.now += 0.2
        view = self.view()
        self.assertTrue(view.stale)
        self.assertEqual(view.fps, 0.0)  # a stopped camera has no rate
        self.assertEqual(self.hub.latest("cam-porch-camera")[0], b"b")  # its last picture is kept

    def test_a_problem_lasts_until_the_next_picture(self):
        self.hub.problem("cam-porch-camera", "cannot be read: [Errno 19] No such device")
        self.assertEqual(self.view().problem, "cannot be read: [Errno 19] No such device")
        self.hub.frame("cam-porch-camera", b"a", 1.0, "frame")
        self.assertIsNone(self.view().problem)

    def test_remove_and_unknown_cameras(self):
        self.hub.frame("cam-nobody", b"a", 1.0, "frame")  # ignored
        self.hub.problem("cam-nobody", "x")
        self.assertIsNone(self.hub.latest("cam-nobody"))
        self.assertEqual(self.hub.ids(), {"cam-porch-camera"})
        self.hub.remove("cam-porch-camera")
        self.assertEqual(self.hub.snapshot(), [])
        self.assertIsNone(self.hub.default_name("cam-porch-camera"))


class FakeNode:
    """What a video node does, scripted: its description and what each read
    returns (a buffer, None for a timeout, or an error to raise)."""

    def __init__(self, card="porch:camera", capabilities=CAPTURE, pixel_format="MJPG", width=640, height=480):
        self.card, self.capabilities, self.pixel_format, self.width, self.height = card, capabilities, pixel_format, width, height
        self.reads = []
        self.open_error = None
        self.opened = self.started = self.closed = 0


class FakeDevice:
    def __init__(self, path, node):
        self.path, self.node = path, node

    def open(self):
        if self.node.open_error:
            raise self.node.open_error
        self.node.opened += 1

    def describe(self):
        node = self.node
        return {"card": node.card, "capabilities": node.capabilities, "pixel_format": node.pixel_format, "width": node.width, "height": node.height}

    def start(self):
        self.node.started += 1

    def read(self, timeout):
        if not self.node.reads:
            return None
        item = self.node.reads.pop(0)
        if isinstance(item, Exception):
            raise item
        return item

    def close(self):
        self.node.closed += 1


def buffer_of(picture, seconds=0, microseconds=0, size=None):
    return (picture + bytes((size or len(picture)) - len(picture)), seconds, microseconds)


class Worker(unittest.TestCase):
    def setUp(self):
        self.hub = camera.CameraHub(stale_after=3.0)
        self.node = FakeNode()
        self.wall = FakeClock(1_796_300_000.0)
        self.mono = FakeClock(900.0)
        self.worker = camera.CameraWorker("/dev/video96", self.hub, lambda path: FakeDevice(path, self.node), wall_clock=self.wall, clock=self.mono)

    def cycle(self, level="INFO"):
        with self.assertLogs("thermalwall.camera", level=level) as logs:
            wait = self.worker.cycle()
        return wait, [record.getMessage() for record in logs.records]

    def quiet_cycle(self):
        """A step that must not log: nothing changed."""
        logger = logging.getLogger("thermalwall.camera")
        with self.assertRaises(AssertionError):
            with self.assertLogs(logger, level="DEBUG"):
                self.result = self.worker.cycle()
        return self.result

    def test_an_mjpg_capture_node_becomes_a_camera(self):
        wait, said = self.cycle()
        self.assertEqual(wait, 0.0)
        self.assertEqual(said, ["/dev/video96: camera 'porch:camera', 640x480 MJPG, waiting for frames"])
        (view,) = self.hub.snapshot()
        self.assertEqual((view.id, view.default_name, view.node, view.width, view.height, view.frames), ("cam-porch-camera", "porch:camera", "/dev/video96", 640, 480, 0))
        self.assertEqual((self.node.opened, self.node.started), (1, 1))

    def test_frames_flow_and_are_cut_to_the_picture(self):
        picture = small_jpeg()
        self.node.reads = [buffer_of(picture, 899, 750_000, size=65536), buffer_of(picture, 899, 850_000, size=65536)]
        _, said = self.cycle()
        self.assertEqual(said[-1], "/dev/video96: delivering frames")
        jpeg, captured = self.hub.latest("cam-porch-camera")
        self.assertEqual(jpeg, picture)  # not the 64 kB the buffer claimed
        self.assertAlmostEqual(captured, self.wall.now - 0.25, places=6)  # the frame's own stamp
        self.assertEqual(self.quiet_cycle(), 0.0)  # the second frame: nothing new to say
        self.assertEqual(self.hub.snapshot()[0].frames, 2)
        self.assertEqual(self.quiet_cycle(), 0.0)  # a timeout: nothing to say either

    def test_a_node_that_is_not_a_capture_device_is_skipped_and_said_once(self):
        self.node.capabilities = camera.CAP_STREAMING | 0x2
        wait, said = self.cycle()
        self.assertEqual(wait, camera.RECHECK_SECONDS)
        self.assertEqual(said, ["/dev/video96: skipped: not a capture device"])
        self.assertEqual(self.quiet_cycle(), camera.RECHECK_SECONDS)  # looked at again, not logged again
        self.assertEqual(self.hub.snapshot(), [])
        self.assertEqual((self.node.started, self.node.closed), (0, 2))

    def test_a_node_with_another_pixel_format_is_skipped_until_it_changes(self):
        self.node.pixel_format = "YUYV"
        self.assertEqual(self.cycle()[1], ["/dev/video96: skipped: pixel format YUYV, not MJPG"])
        self.node.pixel_format = "MJPG"  # the node was made again, in the camera's own format
        self.assertIn("waiting for frames", self.cycle()[1][0])
        self.assertEqual(len(self.hub.snapshot()), 1)

    def test_a_read_error_is_a_problem_on_the_tile_and_one_log_line(self):
        self.cycle()
        self.node.reads = [OSError(19, "No such device")]
        wait, said = self.cycle("WARNING")
        self.assertEqual(wait, camera.RETRY_SECONDS)
        self.assertEqual(said, ["/dev/video96: cannot be read: [Errno 19] No such device"])
        self.assertEqual(self.hub.snapshot()[0].problem, "cannot be read: [Errno 19] No such device")
        self.assertEqual(self.node.closed, 1)

        # The board is back: the node is opened again and frames return.
        self.node.reads = [buffer_of(small_jpeg())]
        _, said = self.cycle()
        self.assertEqual(said[-1], "/dev/video96: delivering frames")
        view = self.hub.snapshot()[0]
        self.assertEqual((view.id, view.problem, view.frames), ("cam-porch-camera", None, 1))

    def test_a_node_that_cannot_be_opened_is_retried_and_said_once(self):
        self.node.open_error = OSError(16, "Resource busy")
        wait, said = self.cycle("WARNING")
        self.assertEqual((wait, said), (camera.RETRY_SECONDS, ["/dev/video96: cannot be opened: [Errno 16] Resource busy"]))
        self.assertEqual(self.quiet_cycle(), camera.RETRY_SECONDS)
        self.node.open_error = None
        self.assertIn("waiting for frames", self.cycle()[1][0])

    def test_a_frame_that_is_not_a_picture(self):
        self.cycle()
        self.node.reads = [(bytes(4096), 899, 0), (bytes(4096), 899, 0), buffer_of(small_jpeg())]
        _, said = self.cycle("WARNING")
        self.assertEqual(said, ["/dev/video96: a frame is not a JPEG picture; waiting for one that is"])
        self.assertEqual(self.hub.snapshot()[0].problem, "its frames are not JPEG pictures")
        self.quiet_cycle()
        self.cycle()
        self.assertIsNone(self.hub.snapshot()[0].problem)

    def test_a_stamp_that_cannot_be_believed_uses_the_arrival_time(self):
        self.cycle()
        self.node.reads = [buffer_of(small_jpeg(), 0, 0)]
        self.cycle()
        view = self.hub.snapshot()[0]
        self.assertEqual((view.capture_time, view.capture_clock), (self.wall.now, "arrival"))


class Source(unittest.TestCase):
    def setUp(self):
        self.hub = camera.CameraHub(stale_after=3.0)
        self.nodes = {
            "/dev/video0": FakeNode(card="Dummy output", capabilities=camera.CAP_STREAMING | 0x2),
            "/dev/video96": FakeNode(card="porch:camera"),
            "/dev/video97": FakeNode(card="shed:camera"),
            "/dev/video98": FakeNode(card="webcam pictures", pixel_format="YUYV"),
        }
        self.listing = ["null", "video0", "video96", "video97", "video98", "tty"]
        self.source = camera.CameraSource(self.hub, "/dev", device_factory=lambda path: FakeDevice(path, self.nodes[path]), lister=lambda directory: list(self.listing))

    def scan_and_step(self):
        with self.assertLogs("thermalwall.camera", level="INFO") as logs:
            for worker in self.source.scan(threads=False):
                worker.cycle()
        return [record.getMessage() for record in logs.records]

    def test_finds_the_cameras_and_says_which_nodes_it_skipped_and_why(self):
        said = self.scan_and_step()
        self.assertEqual([view.id for view in self.hub.snapshot()], ["cam-porch-camera", "cam-shed-camera"])
        self.assertIn("/dev/video0: skipped: not a capture device", said)
        self.assertIn("/dev/video98: skipped: pixel format YUYV, not MJPG", said)
        self.assertEqual(self.source.scan(threads=False), [])  # nothing new the second time

    def test_a_node_that_goes_is_dropped_and_found_again_when_it_returns(self):
        self.scan_and_step()
        self.listing.remove("video97")
        with self.assertLogs("thermalwall.camera", level="INFO") as logs:
            self.source.scan(threads=False)
        self.assertEqual([record.getMessage() for record in logs.records], ["/dev/video97: node is gone"])
        self.assertEqual([view.id for view in self.hub.snapshot()], ["cam-porch-camera"])
        self.listing.append("video97")
        self.scan_and_step()
        self.assertEqual([view.id for view in self.hub.snapshot()], ["cam-porch-camera", "cam-shed-camera"])

    def test_two_nodes_with_one_name_are_two_cameras(self):
        self.nodes["/dev/video97"].card = "porch:camera"
        self.scan_and_step()
        self.assertEqual([view.id for view in self.hub.snapshot()], ["cam-porch-camera", "cam-porch-camera-video97"])

    def test_a_directory_that_cannot_be_listed_is_said_once_and_nothing_crashes(self):
        def broken(directory):
            raise FileNotFoundError(2, "No such file or directory")

        source = camera.CameraSource(self.hub, "/dev", lister=broken)
        with self.assertLogs("thermalwall.camera", level="WARNING") as logs:
            self.assertEqual(source.scan(threads=False), [])
            self.assertEqual(source.scan(threads=False), [])
        self.assertEqual(len(logs.records), 1)

    def test_the_reading_thread_survives_and_stops(self):
        self.listing = ["video96"]
        self.nodes["/dev/video96"].reads = [buffer_of(small_jpeg()) for _ in range(3)]
        with self.assertLogs("thermalwall.camera", level="INFO"):
            self.source.scan()
            for _ in range(200):
                if self.hub.snapshot() and self.hub.snapshot()[0].frames == 3:
                    break
                import time

                time.sleep(0.01)
            self.assertEqual(self.hub.snapshot()[0].frames, 3)
            self.listing = []
            self.source.scan()
            for _ in range(300):
                if not self.hub.snapshot():
                    break
                import time

                time.sleep(0.01)
        self.assertEqual(self.hub.snapshot(), [])
        self.source.stop()


class SimulatedCamera(unittest.TestCase):
    def test_one_labelled_simulated_camera_without_a_picture(self):
        hub = camera.CameraHub(stale_after=3.0)
        source = camera.SimCameraSource(hub, wall_clock=lambda: 1234.5)
        self.assertTrue(source.simulated)
        source.load()
        (view,) = hub.snapshot()
        self.assertEqual((view.id, view.default_name, view.node, view.simulated, view.width, view.height), ("cam-sim-1", "sim_1:camera", "simulated", True, 320, 240))
        self.assertEqual(view.frames, 0)
        source.publish_once()
        source.publish_once()
        (view,) = hub.snapshot()
        self.assertEqual((view.frames, view.capture_time, view.capture_clock, view.problem, view.stale), (2, 1234.5, "frame", None, False))
        # The app ships no image files: a simulated camera has no picture at all.
        self.assertEqual(hub.latest("cam-sim-1"), (None, 1234.5))
        self.assertTrue(hub.is_simulated("cam-sim-1"))
        self.assertFalse(hub.is_simulated("cam-nobody"))

    def test_the_example_holds_no_image_files(self):
        images = (".jpg", ".jpeg", ".png", ".gif", ".svg", ".webp", ".ico")
        found = [os.path.join(folder, name) for folder, _, names in os.walk(EXAMPLE) for name in names if name.lower().endswith(images)]
        self.assertEqual(found, [])
        with open(os.path.join(EXAMPLE, "static", "index.html"), encoding="utf-8") as handle:
            self.assertNotIn("data:image", handle.read())  # and none hidden in the page


class FakeSource:
    error = None


class FakeEmitter:
    event_name = "thermal_alert"

    def emit(self, alert):
        return app.WENDY_DATA_UNAVAILABLE


class Api(unittest.TestCase):
    """The API handlers, with a camera hub fed by hand."""

    PICTURE = small_jpeg()

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.clock = FakeClock(100.0)
        self.hub = sensors.SensorHub(stale_after=3.0, clock=self.clock)
        self.cameras = camera.CameraHub(stale_after=3.0, clock=self.clock)
        self.cameras.announce("cam-porch-camera", "/dev/video96", "porch:camera", 640, 480)
        self.wall = self.new_wall()

    def new_wall(self, library=None):
        return app.ThermalWall(
            "ros2", self.hub, FakeSource(), Store(self.tmp.name), FakeEmitter(), clock=self.clock, wall_clock=lambda: 5000.0 + self.clock.now,
            cameras=self.cameras, library=library,
        )  # fmt: skip

    def call(self, method, path, body=None):
        answer = self.wall.handle(method, path, b"" if body is None else json.dumps(body).encode())
        status, content_type, payload = answer
        if content_type == app.JSON:
            return status, json.loads(payload)
        return status, payload

    def thermal(self):
        self.hub.ingest_image("/sensorlink/porch/thermal", "16SC1", 1, 1, 2, False, struct.pack("<h", 1000))

    def test_state_lists_cameras_without_their_pictures(self):
        self.thermal()
        self.cameras.frame("cam-porch-camera", self.PICTURE, 5099.5, "frame")
        self.clock.now += 0.2
        self.cameras.frame("cam-porch-camera", self.PICTURE, 5099.7, "frame")
        status, state = self.call("GET", "/api/state")
        self.assertEqual(status, 200)
        (listed,) = state["cameras"]
        self.assertEqual(
            listed,
            {
                "id": "cam-porch-camera",
                "name": "porch:camera",
                "default_name": "porch:camera",
                "custom_name": None,
                "node": "/dev/video96",
                "width": 640,
                "height": 480,
                "frames_per_second": 5.0,
                "capture_time": 5099.7,
                "capture_clock": "frame",
                "age_seconds": 0.5,
                "quiet_seconds": 0.0,
                "stale": False,
                "problem": None,
                "simulated": False,
                "frame": 2,
            },
        )
        # Sensors and cameras are separate lists: a rule's sensor list never holds a camera.
        self.assertEqual([s["id"] for s in state["sensors"]], ["/sensorlink/porch/thermal"])

    def test_stale_and_problem_are_in_the_state(self):
        self.cameras.frame("cam-porch-camera", self.PICTURE, 5100.0, "frame")
        self.cameras.problem("cam-porch-camera", "cannot be read: [Errno 19] No such device")
        self.clock.now += 8.0
        listed = self.call("GET", "/api/state")[1]["cameras"][0]
        self.assertEqual((listed["stale"], listed["quiet_seconds"], listed["age_seconds"], listed["frames_per_second"]), (True, 8.0, 8.0, 0.0))
        self.assertEqual(listed["problem"], "cannot be read: [Errno 19] No such device")

    def test_the_latest_picture_with_its_capture_time(self):
        self.cameras.frame("cam-porch-camera", self.PICTURE, 5099.25, "frame")
        answer = self.wall.handle("GET", "/api/cameras/cam-porch-camera/frame.jpg")
        status, content_type, payload = answer
        self.assertEqual((status, content_type, payload), (200, "image/jpeg", self.PICTURE))
        self.assertEqual(answer.headers, {"X-Capture-Time": "5099.250000"})

    def test_pictures_that_cannot_be_served(self):
        status, payload = self.call("GET", "/api/cameras/cam-porch-camera/frame.jpg")
        self.assertEqual((status, payload), (404, b"camera cam-porch-camera has delivered no picture yet\n"))
        self.assertEqual(self.call("GET", "/api/cameras/cam-nobody/frame.jpg"), (404, b"no such camera: cam-nobody\n"))
        self.assertEqual(self.call("GET", "/api/cameras/..%2Fsecret/frame.jpg")[0], 400)
        self.assertEqual(self.call("POST", "/api/cameras/cam-porch-camera/frame.jpg")[0], 405)
        self.assertEqual(self.call("GET", "/api/cameras/cam-porch-camera")[0], 404)

    def test_a_camera_is_renamed_like_a_sensor_and_the_name_is_kept(self):
        status, renamed = self.call("PUT", "/api/sensors/name", {"id": "cam-porch-camera", "name": " Porch  door "})
        self.assertEqual(status, 200)
        self.assertEqual(renamed, {"id": "cam-porch-camera", "name": "Porch door", "default_name": "porch:camera", "custom_name": "Porch door"})
        self.wall = self.new_wall()  # a restart reads the same file
        listed = self.call("GET", "/api/state")[1]["cameras"][0]
        self.assertEqual((listed["name"], listed["custom_name"], listed["default_name"]), ("Porch door", "Porch door", "porch:camera"))
        status, cleared = self.call("PUT", "/api/sensors/name", {"id": "cam-porch-camera", "name": ""})
        self.assertEqual((cleared["name"], cleared["custom_name"]), ("porch:camera", None))
        self.assertEqual(self.call("PUT", "/api/sensors/name", {"id": "cam-nobody", "name": "x"})[0], 404)

    def test_rules_stay_thermal_only(self):
        self.thermal()
        rule = {"sensor": "cam-porch-camera", "metric": "max", "comparison": "above", "threshold": 30, "hold_seconds": 0, "recipient": "Dana"}
        status, message = self.call("POST", "/api/rules", rule)
        self.assertEqual(status, 400)
        self.assertIn(b"sensor must be a sensor id", message)
        # An any-sensor rule judges the thermal sensor and nothing of the camera.
        self.call("POST", "/api/rules", dict(rule, sensor="*", threshold=10))
        self.cameras.frame("cam-porch-camera", self.PICTURE, 5100.0, "frame")
        with self.assertLogs("thermalwall", level="INFO"):
            self.wall.tick()
        self.assertEqual([a["sensor_id"] for a in self.call("GET", "/api/state")[1]["alerts"]], ["/sensorlink/porch/thermal"])

    def test_the_campaign_file_holds_sensors_not_cameras(self):
        self.thermal()
        text = self.wall.handle("GET", "/api/campaign.yaml")[2].decode()
        self.assertEqual([line.strip() for line in text.splitlines() if "ros2:" in line], ["- ros2: /sensorlink/porch/thermal"])

    def test_a_moment_replays_with_cameras_on_the_live_wall(self):
        self.wall = self.new_wall(library=moments.EpisodeLibrary(FIXTURES))
        self.cameras.frame("cam-porch-camera", self.PICTURE, 5100.0, "frame")
        status, moment = self.call("GET", "/api/moments/episode-with-preroll")
        self.assertEqual(status, 200)
        self.assertEqual(len(moment["sensors"]), 3)
        self.assertNotIn("cameras", moment)

    def test_a_simulated_camera_is_listed_but_has_no_picture_to_fetch(self):
        source = camera.SimCameraSource(self.cameras, wall_clock=lambda: 5100.0)
        source.load()
        source.publish_once()
        listed = {c["id"]: c for c in self.call("GET", "/api/state")[1]["cameras"]}["cam-sim-1"]
        self.assertEqual((listed["simulated"], listed["frame"], listed["width"], listed["height"], listed["node"]), (True, 1, 320, 240, "simulated"))
        self.assertEqual((listed["capture_time"], listed["stale"], listed["problem"]), (5100.0, False, None))
        status, payload = self.call("GET", "/api/cameras/cam-sim-1/frame.jpg")
        self.assertEqual((status, payload), (404, b"camera cam-sim-1 is simulated and has no picture\n"))
        # It is renamed like any camera.
        self.assertEqual(self.call("PUT", "/api/sensors/name", {"id": "cam-sim-1", "name": "Rehearsal"})[1]["name"], "Rehearsal")

    def test_a_wall_without_cameras_lists_none(self):
        wall = app.ThermalWall("ros2", self.hub, FakeSource(), Store(self.tmp.name), FakeEmitter())
        status, _, payload = wall.handle("GET", "/api/state")
        self.assertEqual(json.loads(payload)["cameras"], [])


class OverHttp(unittest.TestCase):
    """The headers a browser sees."""

    def test_the_picture_is_not_cached_and_carries_its_capture_time(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        cameras = camera.CameraHub()
        cameras.announce("cam-porch-camera", "/dev/video96", "porch:camera", 640, 480)
        cameras.frame("cam-porch-camera", Api.PICTURE, 1796300000.125, "frame")
        wall = app.ThermalWall("ros2", sensors.SensorHub(3.0), FakeSource(), Store(tmp.name), FakeEmitter(), cameras=cameras)
        server = ThreadingHTTPServer(("127.0.0.1", 0), app.make_handler(wall, os.path.join(EXAMPLE, "static", "index.html")))
        self.addCleanup(server.server_close)
        import threading

        threading.Thread(target=server.serve_forever, daemon=True).start()
        self.addCleanup(server.shutdown)
        base = f"http://127.0.0.1:{server.server_address[1]}"
        with urllib.request.urlopen(base + "/api/cameras/cam-porch-camera/frame.jpg", timeout=5) as response:
            self.assertEqual(response.status, 200)
            self.assertEqual(response.headers["Content-Type"], "image/jpeg")
            self.assertEqual(response.headers["Cache-Control"], "no-store")
            self.assertEqual(response.headers["X-Capture-Time"], "1796300000.125000")
            self.assertEqual(response.read(), Api.PICTURE)
        with contextlib.redirect_stderr(io.StringIO()):  # the server's line about the 404
            with self.assertRaises(urllib.error.HTTPError) as raised:
                urllib.request.urlopen(base + "/api/cameras/cam-nobody/frame.jpg", timeout=5)
        self.assertEqual(raised.exception.code, 404)
        raised.exception.close()


class Configuration(unittest.TestCase):
    def source(self, **env):
        config = app.Config(env)
        return config, app.make_camera_source(config, camera.CameraHub())

    def test_cameras_are_on_by_default_beside_the_live_sensors(self):
        config, source = self.source()
        self.assertTrue(config.cameras)
        self.assertIsInstance(source, camera.CameraSource)

    def test_simulated_mode_has_a_simulated_camera_and_opens_no_real_one(self):
        self.assertIsInstance(self.source(THERMAL_WALL_SOURCE="sim")[1], camera.SimCameraSource)

    def test_cameras_can_be_switched_off_and_a_replay_only_wall_has_none(self):
        for value in ("off", "0", "false", "no", "OFF"):
            self.assertIsNone(self.source(THERMAL_WALL_CAMERAS=value)[1])
            self.assertIsNone(self.source(THERMAL_WALL_SOURCE="sim", THERMAL_WALL_CAMERAS=value)[1])
        self.assertIsNone(self.source(THERMAL_WALL_SOURCE="none")[1])
        self.assertIsNotNone(self.source(THERMAL_WALL_CAMERAS="on")[1])


if __name__ == "__main__":
    unittest.main()
