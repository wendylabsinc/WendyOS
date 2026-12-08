"""Live or rendered camera exposures and image-only known-map localization."""
import base64
import copy
from dataclasses import dataclass
import hashlib
import io
import json
import math
import os
import select
from pathlib import Path
import subprocess
import threading
import time
import xml.etree.ElementTree as ET

import mujoco
import numpy as np
from PIL import Image

from .scene import OBSTACLES, xml

CAMERA = {"width": 160, "height": 90, "height_m": 1.2, "fovy_deg": 60.}
MAX_FRAME_AGE_SECONDS = 10
# These are renderer inputs only. They are never supplied to Localizer.infer.
RIGS = {"living_camera": (-3.4, -2.5, .7), "kitchen_camera": (2.2, -1.7, -.6),
        "bedroom_camera": (1.9, 1.3, 1.)}


@dataclass(frozen=True)
class LiveExposure:
    row: dict
    source_jpeg: bytes
    lens: dict | None
    display_preview: str
    source_jpeg_sha256: str | None = None


def jpeg_data_url(image, quality):
    encoded = io.BytesIO()
    image.save(encoded, format="JPEG", quality=quality)
    return "data:image/jpeg;base64," + base64.b64encode(encoded.getvalue()).decode("ascii")


def live_previews(jpeg, original=False):
    with Image.open(io.BytesIO(jpeg)) as image:
        if image.format != "JPEG" or max(image.size) > 4096:
            raise ValueError("Unsupported live camera frame")
        source_size = image.size
        # Ask libjpeg to decode at reduced size. Localization decodes the original
        # full JPEG only when it is ready to process this particular exposure.
        target = (480, 360) if original else (960, 720)
        image.draft("RGB", target)
        preview = image if image.mode == "RGB" else image.convert("RGB")
        if original:
            display = "data:image/jpeg;base64," + base64.b64encode(jpeg).decode("ascii")
        else:
            preview.thumbnail(target, Image.Resampling.BICUBIC)
            display = jpeg_data_url(preview, 75)
        preview.thumbnail((480, 360), Image.Resampling.BILINEAR)
        return source_size, display, jpeg_data_url(preview, 85)


def scene_hash():
    return hashlib.sha256((xml() + json.dumps(CAMERA, sort_keys=True)).encode()).hexdigest()


def valid_pose(xy):
    x, y = xy
    return (-5.5 <= x <= 5.5 and -3.5 <= y <= 3.5 and
            not any(abs(x - ox) < sx + .25 and abs(y - oy) < sy + .25 for _, ox, oy, sx, sy in OBSTACLES))


class CameraRenderer:
    def __init__(self, site=None):
        self.site = site
        root = ET.fromstring(site.xml() if site else xml())
        ET.SubElement(root.find("visual"), "quality", offsamples="0")
        rig = ET.SubElement(root.find("worldbody"), "body", name="vision_rig", mocap="true")
        ET.SubElement(rig, "camera", name="vision", xyaxes="0 -1 0 0 0 1", fovy=str(CAMERA["fovy_deg"]))
        self.model = mujoco.MjModel.from_xml_string(ET.tostring(root, encoding="unicode"))
        self.data = mujoco.MjData(self.model)
        self.rig = self.model.body_mocapid[self.model.body("vision_rig").id]
        self.renderer = mujoco.Renderer(self.model, height=CAMERA["height"], width=CAMERA["width"])

    def capture(self, pose, robots=()):
        for name in (() if self.site else ("helper", "vacuum")):
            position = next((r["position"] for r in robots if r["id"] == name), [-20., -20.])
            for axis, value in zip(("x", "y"), position):
                self.data.qpos[self.model.joint(name + "_" + axis).qposadr[0]] = value
        self.data.mocap_pos[self.rig] = [*pose[:2], CAMERA["height_m"]]
        self.data.mocap_quat[self.rig] = [math.cos(pose[2] / 2), 0, 0, math.sin(pose[2] / 2)]
        mujoco.mj_forward(self.model, self.data)
        self.renderer.update_scene(self.data, camera="vision")
        return self.renderer.render().copy()

    def close(self):
        self.renderer.close()


class LiveCamera:
    """Capture on the gateway through its authenticated Wendy camera API."""
    def __init__(self, source):
        found = subprocess.run(["wendy", "--json", "device", "camera", "list", "--device", "127.0.0.1:50052"],
                               capture_output=True, text=True, timeout=8, check=True)
        matches = [item for item in json.loads(found.stdout)
                   if source in (item.get("stable_id"), item.get("name"))]
        if len(matches) != 1 or not matches[0].get("online"):
            raise ValueError("Selected live camera is not online")
        self.name = matches[0]["name"].split(":")[0]
        self.camera_name = matches[0]["name"]
        self.path = matches[0]["path"]
        self.source = matches[0]["stable_id"]
        native_id = os.environ.get("HOUSE_NATIVE_CAMERA_ID")
        if native_id is not None and (not native_id or native_id != self.source):
            raise ValueError("Selected camera differs from the native camera identity")
        self.native = None
        if native_id:
            from .native_camera import SharedJPEG
            self.native = SharedJPEG()
        self.processes = []
        self.pending = bytearray()
        self.reload_lens()

    def reload_lens(self):
        self.lens = None
        profile = Path('/data/camera-lens.json')
        if profile.is_file() and profile.stat().st_size <= 4096:
            try:
                lens = json.loads(profile.read_text())
                if lens.get('source') == self.source:
                    self.lens = lens
            except (OSError, ValueError, AttributeError):
                pass

    def _open(self):
        source = subprocess.Popen(["wendy", "device", "camera", "view", "--device", "127.0.0.1:50052",
                                   "--stable-id", self.source, "--stdout", "--non-interactive"],
                                  stdout=subprocess.PIPE, stderr=subprocess.DEVNULL)
        self.processes.append(source)
        # Keep real exposures only. An fps filter would synthesize extra frames
        # on a slow source. The decoder's multipart length bounds each JPEG.
        decoder = subprocess.Popen(["ffmpeg", "-v", "error", "-probesize", "32768", "-analyzeduration", "0",
                                    "-fflags", "+discardcorrupt", "-err_detect", "explode", "-thread_type", "slice",
                                    "-use_wallclock_as_timestamps", "1", "-i", "pipe:0",
                                    "-vf", "select=isnan(prev_selected_t)+gte(t-prev_selected_t\\,.1)",
                                    "-vsync", "0", "-flush_packets", "1", "-f", "mpjpeg",
                                    "-vcodec", "mjpeg", "-threads", "1", "-q:v", "2", "pipe:1"],
                                   stdin=source.stdout, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL)
        self.processes.append(decoder)
        source.stdout.close()

    def _jpeg(self):
        stream = self.processes[-1].stdout
        deadline = time.monotonic() + 8
        length = None
        while True:
            if length is None:
                marker = self.pending.find(b"\r\n\r\n")
                if marker >= 0:
                    header = bytes(self.pending[:marker]).lower().strip().splitlines()
                    sizes = [line.partition(b":")[2].strip() for line in header if line.startswith(b"content-length:")]
                    if b"--ffmpeg" not in header or len(sizes) != 1 or not sizes[0].isdigit():
                        raise ValueError("Invalid live camera frame header")
                    length = int(sizes[0])
                    if not 4 <= length <= 16 << 20:
                        raise ValueError("Invalid live camera frame length")
                    del self.pending[:marker+4]
                elif len(self.pending) > 1024:
                    raise ValueError("Missing live camera frame header")
            if length is not None and len(self.pending) >= length:
                jpeg = bytes(self.pending[:length])
                del self.pending[:length]
                return jpeg
            remaining = deadline - time.monotonic()
            if remaining <= 0 or not select.select([stream], [], [], remaining)[0]:
                raise ValueError("Timed out waiting for a real camera frame")
            chunk = os.read(stream.fileno(), 65536)
            if not chunk:
                raise ValueError("Camera stream closed")
            self.pending.extend(chunk)

    def capture_jpeg(self):
        try:
            if not self.processes:
                self._open()
            return self._jpeg()
        except (OSError, ValueError, subprocess.SubprocessError):
            self.close()
            raise

    def exposure(self):
        if self.native is None:
            jpeg = self.capture_jpeg()
            return jpeg, time.time()
        try:
            if self.native.fd is None:
                from .native_camera import selected_share
                result = subprocess.run(["wendy", "--json", "device", "hardware", "list", "--category", "camera",
                                         "--device", "127.0.0.1:50052"], capture_output=True, text=True,
                                        timeout=6, check=True)
                path, size = selected_share(json.loads(result.stdout), self.source, os.getenv("WENDY_APP_ID"))
                self.native.open(path, self.camera_name, size)
                self.path = path
            return self.native.read()
        except (OSError, ValueError, subprocess.SubprocessError):
            self.native.close()
            raise

    def capture(self):
        jpeg, _ = self.exposure()
        with Image.open(io.BytesIO(jpeg)) as image:
            if image.format != "JPEG" or max(image.size) > 4096:
                raise ValueError("Unsupported live camera frame")
            return np.asarray(image.convert("RGB"))

    def close(self):
        if self.native is not None:
            self.native.close()
        for process in reversed(self.processes):
            if process.poll() is None:
                process.terminate()
            try:
                process.wait(timeout=.5)
            except subprocess.TimeoutExpired:
                process.kill()
                process.wait()
            if process.stdout:
                process.stdout.close()
        self.processes.clear()
        self.pending.clear()


class Vision:
    def __init__(self, world, directory, live_source="", training_directory=""):
        self.live_source = live_source
        self.world, self.directory = world, directory
        self.lock, self.stop = threading.Lock(), threading.Event()
        self.frames, self.rows = {}, []
        self.capture_changed = threading.Condition(self.lock)
        self.live_sample = None
        self.capture_thread = None
        self.status = "loading" if directory else "not_configured"
        self.error = ""
        self.evaluation = None
        self.site = None
        self.thread = None
        self.training = None
        self.calibration = None
        self.references = None
        if live_source and directory:
            from .landmarks import Training
            from .calibration import Calibration
            from .references import ReferenceBank
            self.training = Training(Path(directory)/"source.wendysite", training_directory)
            self.calibration = Calibration(Path(training_directory).parent/'camera-lens.json')
            self.references = ReferenceBank(directory, Path(training_directory).parent/'gaussian-references')
        if directory:
            self.thread = threading.Thread(target=self.run, name="camera-localization", daemon=True)
            self.thread.start()

    def snapshot(self, with_images=False):
        with self.world.lock:
            run_id = self.world.run_id
        with self.lock:
            rows = copy.deepcopy(self.rows)
            for row in rows:
                if time.time() - row["captured_at"] > MAX_FRAME_AGE_SECONDS or row["run_id"] != run_id or self.status != "ready":
                    row.update(status="stale", pose=None, candidate_pose=None)
            result = {"status": self.status, "error": self.error, "cameras": rows, "live": bool(self.live_source),
                    "max_frame_age_seconds": MAX_FRAME_AGE_SECONDS,
                    "evaluation": self.evaluation,
                    "training": self.training.snapshot() if self.training else None,
                    "calibration": self.calibration.snapshot() if self.calibration else None,
                    "references": self.references.snapshot() if self.references else None,
                    "site": self.site.summary() if self.site else None,
                    "scope": ("Gaussian RGB/depth reference views use ALIKED and LightGlue on this device. When the reference views yield no geometric solution, the camera also checks physical landmarks from the scan. Geometry uses the measured lens when saved, otherwise nominal or estimated intrinsics. Live position accuracy has not been measured."
                              if self.live_source else "Rendered RGB tests against the imported room scan; calibrated height and field of view. Live-camera accuracy is unverified."
                              if self.site else "RGB estimates in a known simulated house; calibrated height and field of view. Not SLAM or real-home calibration.")}

            if with_images:
                result["images"] = {key: "data:image/jpeg;base64,"+base64.b64encode(value).decode()
                                    for key, value in self.frames.items()}
                if self.fresh_exposure(run_id):
                    result["live_capture"] = self.live_sample.row
            return result

    def fresh_exposure(self, run_id):
        sample = self.live_sample
        return (sample is not None and sample.row["run_id"] == run_id
                and 0 <= time.time() - sample.row["captured_at"] < MAX_FRAME_AGE_SECONDS)

    def preview_snapshot(self):
        with self.world.lock, self.lock:
            result = dict(live=bool(self.live_source), max_frame_age_seconds=MAX_FRAME_AGE_SECONDS,
                          site=self.site.summary() if self.site else None)
            if self.fresh_exposure(self.world.run_id):
                result["live_capture"] = dict(self.live_sample.row, preview=self.live_sample.display_preview)
                if self.live_sample.source_jpeg_sha256:
                    result["live_capture"]["source_jpeg_sha256"] = self.live_sample.source_jpeg_sha256
            return result

    @staticmethod
    def thumbnail(rgb):
        image = io.BytesIO()
        thumb = Image.fromarray(rgb)
        thumb.thumbnail((480, 360))
        thumb.save(image, format="JPEG", quality=85)
        return image.getvalue()

    def capture_live(self, renderer):
        # This is the single camera owner. Keep only the most recent exposure;
        # geometric localization consumes it independently at its own rate.
        seq = 0
        while not self.stop.is_set():
            with self.world.lock:
                run = self.world.run_id
            try:
                jpeg, at = renderer.exposure()
                original = renderer.native is not None
                size, display, small = live_previews(jpeg, original)
                renderer.reload_lens()
                lens = renderer.lens
                row = dict(id=renderer.name, source=renderer.source, frame=self.site.summary()["coordinate_frame"],
                           run_id=run, sequence=seq, captured_at=at, origin="live", status="observing",
                           image_width=size[0], image_height=size[1], preview=small)
                if original:
                    row.update(capture_clock="v4l2_monotonic")
                if lens and lens.get("source") == renderer.source:
                    if lens.get("measured_calibration") is True:
                        row.update(calibration_verified=True, lens_profile=lens)
                    else:
                        row["nominal_horizontal_fov_deg"] = lens.get("nominal_horizontal_fov_deg")
                with self.world.lock:
                    current = self.world.run_id
                if current != run:
                    continue
                with self.capture_changed:
                    digest = renderer.native.last_digest.hex() if original else None
                    self.live_sample = LiveExposure(row, jpeg, lens, display, digest)
                    self.capture_changed.notify_all()
                seq += 1
            except (OSError, ValueError, subprocess.SubprocessError) as error:
                with self.capture_changed:
                    self.live_sample = None
                    self.rows, self.frames, self.status, self.error = [], {}, "unavailable", str(error)
                    self.capture_changed.notify_all()
                self.stop.wait(2)

    def localize_live(self, localizer, rgb, lens):
        """Try both sources of scan landmarks on the same exposure."""
        localizer.lens_profile = lens
        reference = None
        if self.references:
            try:
                reference = self.references.infer(rgb, lens)
            except Exception as error:
                self.references.state = dict(self.references.state, message="Learned matching failed: "+str(error))
        if reference is None:
            return localizer.infer(rgb)
        if reference["status"] == "estimated":
            return reference
        # Two solved but incompatible reference hypotheses must stay ambiguous.
        if any(c.get("solver_reason") == 0 for c in reference.get("candidates", [])):
            return reference
        try:
            landmarks = localizer.infer(rgb)
        except Exception as error:
            reference["landmark_check"] = dict(status="unavailable", reason=type(error).__name__)
            return reference
        if (landmarks.get("status") == "estimated" and landmarks.get("solver_reason") == 0
                and landmarks.get("frame") == reference.get("frame")
                and landmarks.get("world_from_camera") is not None):
            return landmarks
        reference["landmark_check"] = {key: landmarks[key] for key in
                                       ("status", "reason", "solver_reason", "matches", "inliers") if key in landmarks}
        return reference

    def run(self):
        renderer = None
        try:
            from camera_runtime import Localizer
            if (Path(self.directory) / "site-scene.json").is_file():
                from .site import SiteScene
                self.site = SiteScene.load(self.directory)
            renderer = LiveCamera(self.live_source) if self.live_source else CameraRenderer(self.site)
            if self.live_source:
                from .landmarks import LandmarkLocalizer
                if not self.site:
                    raise ValueError("Live localization requires an imported scan with real landmarks")
                if self.site.preview["archive_sha256"] != hashlib.sha256((Path(self.directory)/"source.wendysite").read_bytes()).hexdigest():
                    raise ValueError("Live landmark map does not match the displayed room scan")
                localizer = LandmarkLocalizer(Path(self.directory)/"source.wendysite", self.training, self.site.floor, renderer.lens)
            else:
                localizer = Localizer(self.directory, self.site.scene_hash(CAMERA) if self.site else scene_hash())
                self.evaluation = json.loads((Path(self.directory) / "report.json").read_text())["held_out"]
                if localizer.info["camera"] != CAMERA:
                    raise ValueError("camera calibration mismatch")
            rigs = self.site.rigs() if self.site else RIGS
            sequence = 0
            last_capture = -1
            if self.live_source:
                self.capture_thread = threading.Thread(target=self.capture_live, args=(renderer,), name="camera-capture", daemon=True)
                self.capture_thread.start()
            while not self.stop.is_set():
                state = self.world.snapshot()
                rows, frames = [], {}
                for name, pose in ({renderer.name: None} if self.live_source else rigs).items():
                    if self.live_source:
                        with self.capture_changed:
                            self.capture_changed.wait_for(lambda: self.stop.is_set() or
                                self.live_sample is not None and self.live_sample.row["sequence"] != last_capture, timeout=1)
                            sample = self.live_sample
                        if self.stop.is_set() or sample is None or sample.row["sequence"] == last_capture:
                            continue
                        exposure, lens = sample.row, sample.lens
                        with Image.open(io.BytesIO(sample.source_jpeg)) as image:
                            rgb = np.asarray(image.convert("RGB"))
                        jpeg = self.thumbnail(rgb)
                        sequence = last_capture = exposure["sequence"]
                        captured = exposure["captured_at"]
                        state["run_id"] = exposure["run_id"]
                    else:
                        try:
                            rgb = renderer.capture(pose, state["robots"])
                        except (OSError, ValueError, subprocess.SubprocessError) as error:
                            with self.lock:
                                self.rows, self.frames, self.status, self.error = [], {}, "unavailable", str(error)
                            self.stop.wait(2)
                            break
                        captured = time.time()
                        jpeg = self.thumbnail(rgb)
                    if self.calibration and self.calibration.snapshot()['state'] in ('collecting', 'solving'):
                        self.calibration.observe(rgb, renderer.source)
                        result = dict(origin='live', method='lens_calibration', status='uncertain', pose=None,
                                      candidate_pose=None, confidence=0., latency_ms=0.,
                                      reason=self.calibration.snapshot()['message'])
                    else:
                        result = self.localize_live(localizer, rgb, lens) if self.live_source else localizer.infer(rgb)
                    if self.live_source:
                        if lens and lens.get("measured_calibration") is True:
                            result["lens_profile"] = {key: lens.get(key) for key in
                                                      ("source", "width", "height", "intrinsics", "distortion")}
                        result.update(source=renderer.source, device_path=renderer.path,
                                      image_width=int(rgb.shape[1]), image_height=int(rgb.shape[0]))
                    frames[name] = jpeg
                    result.update(id=name, captured_at=captured, sequence=sequence, run_id=state["run_id"],
                                  image_sha256=hashlib.sha256(rgb.tobytes()).hexdigest())
                    rows.append(result)
                if rows:
                    with self.lock:
                        self.rows, self.frames, self.status, self.error = rows, frames, "ready", ""
                    if self.live_source:
                        from .landmarks import save
                        # Bounded audit of fresh inference outcomes. Images stay in memory.
                        audit = getattr(self, "live_audit", [])
                        audit.extend(copy.deepcopy(rows))
                        self.live_audit = audit[-100:]
                        save(self.training.directory/"live-test.json", {"ground_truth_available": False,
                             "frames": self.live_audit, "note": "Live geometric checks, not surveyed position accuracy"})
                sequence += 1
                self.stop.wait(.1 if self.live_source else 2)
        except Exception as error:
            with self.lock:
                self.status, self.error = "unavailable", str(error)
        finally:
            self.stop.set()
            with self.capture_changed:
                self.capture_changed.notify_all()
            if self.capture_thread:
                self.capture_thread.join(timeout=10)
            if renderer:
                renderer.close()

    def close(self):
        self.stop.set()
        if self.thread:
            self.thread.join(timeout=10)
