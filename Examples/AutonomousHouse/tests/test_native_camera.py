import base64
import errno
import hashlib
import io
import os
import stat
import struct
import time
import unittest
from unittest.mock import MagicMock, patch

from PIL import Image

from house import native_camera as video
from house.vision import LiveCamera, Vision
from house.world import World


def jpeg_bytes(color):
    dest = io.BytesIO()
    Image.new("RGB", (2048, 1536), color).save(dest, format="JPEG")
    return dest.getvalue()


def buffer_at(stamp):
    buf = video.buffer()
    struct.pack_into("=qq", buf, 24, *divmod(stamp, 1_000_000))
    return buf


class SharedCameraTests(unittest.TestCase):
    def test_selects_only_the_named_sources_native_time_stamped_app_share(self):
        state = "dev.wendy.house [format native, stamp time] (idle)"
        props = {"stable_id": "sensorlink:42", "share_mode_native": "2048x1536 MJPG, 30 fps", "share_state": state}
        row = dict(device_path="/dev/video96", properties=props)
        self.assertEqual(video.selected_share([row], "sensorlink:42", "dev.wendy.house"),
                         ("/dev/video96", (2048, 1536)))
        for key, value in (("stable_id", "sensorlink:another"), ("share_mode_native", "1280x720 H264, 15 fps"),
                           ("share_state", state.replace("native", "pixels")), ("share_state", ""),
                           ("share_state", state.replace("time", "frame")),
                           ("share_state", state.replace("idle", "not sharing: its start's cover failed")),
                           ("share_state", state.replace("dev.wendy.house", "another.dev.wendy.house"))):
            with self.subTest(key=key, value=value), self.assertRaises(ValueError):
                video.selected_share([dict(row, properties=dict(props, **{key: value}))], "sensorlink:42", "dev.wendy.house")

    def test_source_time_is_preserved_and_virtual_repeats_are_not_fresh_observations(self):
        camera = video.SharedJPEG()
        red, blue = jpeg_bytes("red"), jpeg_bytes("blue")
        with patch("house.native_camera.time.monotonic", return_value=101), patch("house.native_camera.time.time", return_value=1001):
            self.assertEqual(camera.accept(buffer_at(100_123_456), red), (red, 1000.123456))
            self.assertIsNone(camera.accept(buffer_at(100_123_456), blue))
            self.assertIsNone(camera.accept(buffer_at(100_234_567), red))
            camera.close()
            self.assertIsNone(camera.accept(buffer_at(100_123_456), red))
            self.assertIsNone(camera.accept(buffer_at(101_000_001), blue))
            self.assertIsNone(camera.accept(buffer_at(50_000_000), blue))
            self.assertEqual(camera.accept(buffer_at(100_500_000), blue), (blue, 1000.5))

    def test_native_node_that_was_not_covered_is_rejected_before_streaming(self):
        camera = video.SharedJPEG()
        opened = MagicMock(st_mode=stat.S_IFCHR, st_rdev=os.makedev(81, 0))
        with patch("os.open", return_value=76), patch("os.close"), patch("os.fstat", return_value=opened), \
                patch("pathlib.Path.read_text", return_value="81:0"), patch("fcntl.ioctl") as ioctl:
            with self.assertRaisesRegex(ValueError, "app's shared camera"):
                camera.open("/dev/video96", "camera-02:camera", (2048,1536))
            ioctl.assert_not_called()
        self.assertIsNone(camera.fd)

    def test_reads_only_used_mjpeg_bytes_from_latest_dequeued_buffer(self):
        camera = video.SharedJPEG()
        camera.fd, camera.streaming = 73, True
        red, blue = jpeg_bytes("red"), jpeg_bytes("blue")
        camera.maps = [red + b"unused", blue + b"unused"]
        buffers = [buffer_at(100_123_456), buffer_at(100_500_000)]
        for index, (buf, data) in enumerate(zip(buffers, (red, blue))):
            struct.pack_into("=IIII", buf, 0, index, 1, len(data), 0)
        records = []

        def ioctl(fd, request, buf):
            records.append(request)
            if request == video.DEQUEUE_BUFFER:
                if not buffers:
                    raise BlockingIOError(errno.EAGAIN, "all frames drained")
                buf[:] = buffers.pop(0)

        with patch("select.select", return_value=([73], [], [])), patch("fcntl.ioctl", side_effect=ioctl), \
                patch("time.monotonic", return_value=101), patch("time.time", return_value=1001):
            self.assertEqual(camera.read(), (blue, 1000.5))
            self.assertEqual(records, [video.DEQUEUE_BUFFER, video.QUEUE_BUFFER] * 2)

    def test_original_jpeg_survives_the_full_resolution_preview_endpoint(self):
        vision = Vision(World(), "")
        vision.live_source = "sensorlink:42"
        vision.site = MagicMock()
        vision.site.summary.return_value = {"coordinate_frame": "real-scan"}
        camera = MagicMock()
        camera.name, camera.source, camera.lens = "camera-02", vision.live_source, None
        original = jpeg_bytes("green")
        camera.native.last_digest = hashlib.sha256(original).digest()
        captured = time.time() - .25

        def exposure():
            vision.stop.set()
            return original, captured

        camera.exposure.side_effect = exposure
        vision.capture_live(camera)
        latest = vision.preview_snapshot()["live_capture"]
        received = base64.b64decode(latest["preview"].split(",")[1])
        self.assertEqual(received, original)
        self.assertEqual(latest["captured_at"], captured)
        self.assertEqual(latest["source_jpeg_sha256"], hashlib.sha256(received).hexdigest())
        self.assertEqual(vision.live_sample.source_jpeg, original)
        legacy = vision.snapshot(with_images=True)["live_capture"]
        self.assertNotIn("source_jpeg_sha256", legacy)
        with Image.open(io.BytesIO(base64.b64decode(legacy["preview"].split(",")[1]))) as image:
            self.assertEqual(image.size,(480,360))

    def test_configured_native_failure_cannot_open_an_h264_subscription(self):
        camera = LiveCamera.__new__(LiveCamera)
        camera.native, camera.source = video.SharedJPEG(), "sensorlink:42"
        with patch("house.vision.subprocess.run", return_value=MagicMock(stdout="[]")), \
                patch("house.vision.subprocess.Popen") as popen:
            with self.assertRaisesRegex(ValueError, "no identified native share"):
                camera.exposure()
            popen.assert_not_called()
