"""Live or rendered camera exposures and image-only known-map localization."""
import copy
import hashlib
import io
import json
import math
from pathlib import Path
import subprocess
import tempfile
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
        self.path = matches[0]["path"]
        self.source = matches[0]["stable_id"]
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

    def capture(self):
        processes = []
        with tempfile.TemporaryFile() as logs:
            try:
                source = subprocess.Popen(["wendy", "device", "camera", "view", "--device", "127.0.0.1:50052",
                                           "--stable-id", self.source, "--stdout", "--non-interactive"],
                                          stdout=subprocess.PIPE, stderr=logs)
                processes.append(source)
                decoder = subprocess.Popen(["ffmpeg", "-v", "error", "-probesize", "32768", "-analyzeduration", "0",
                                            "-i", "pipe:0", "-frames:v", "1",
                                            "-f", "image2pipe", "-vcodec", "mjpeg", "-q:v", "2", "pipe:1"],
                                           stdin=source.stdout, stdout=subprocess.PIPE, stderr=logs)
                processes.append(decoder)
                source.stdout.close()
                raw, _ = decoder.communicate(timeout=8)
                # Joining an H.264 stream between keyframes can report startup
                # decode errors and still produce a complete subsequent JPEG.
                if not raw or not raw.endswith(b'\xff\xd9'):
                    raise ValueError("Live camera returned no complete RGB frame")
                return np.asarray(Image.open(io.BytesIO(raw)).convert("RGB"))
            finally:
                for process in reversed(processes):
                    if process.poll() is None:
                        process.terminate()
                    try:
                        process.wait(timeout=.5)
                    except subprocess.TimeoutExpired:
                        process.kill()
                        process.wait()
                    if process.stdout:
                        process.stdout.close()

    def close(self):
        pass


class Vision:
    def __init__(self, world, directory, live_source="", training_directory=""):
        self.live_source = live_source
        self.world, self.directory = world, directory
        self.lock, self.stop = threading.Lock(), threading.Event()
        self.frames, self.rows = {}, []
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

    def snapshot(self):
        with self.world.lock:
            run_id = self.world.run_id
        with self.lock:
            rows = copy.deepcopy(self.rows)
            for row in rows:
                if time.time() - row["captured_at"] > MAX_FRAME_AGE_SECONDS or row["run_id"] != run_id or self.status != "ready":
                    row.update(status="stale", pose=None, candidate_pose=None)
            return {"status": self.status, "error": self.error, "cameras": rows, "live": bool(self.live_source),
                    "max_frame_age_seconds": MAX_FRAME_AGE_SECONDS,
                    "evaluation": self.evaluation,
                    "training": self.training.snapshot() if self.training else None,
                    "calibration": self.calibration.snapshot() if self.calibration else None,
                    "references": self.references.snapshot() if self.references else None,
                    "site": self.site.summary() if self.site else None,
                    "scope": ("Gaussian RGB/depth reference views use ALIKED and LightGlue on this device. The real-landmark matcher is available while references are being built. Geometry uses the measured lens when saved, otherwise nominal or estimated intrinsics. Live position accuracy has not been measured."
                              if self.live_source else "Rendered RGB tests against the imported room scan; calibrated height and field of view. Live-camera accuracy is unverified."
                              if self.site else "RGB estimates in a known simulated house; calibrated height and field of view. Not SLAM or real-home calibration.")}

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
            while not self.stop.is_set():
                state = self.world.snapshot()
                rows, frames = [], {}
                for name, pose in ({renderer.name: None} if self.live_source else rigs).items():
                    try:
                        rgb = renderer.capture() if self.live_source else renderer.capture(pose, state["robots"])
                    except (OSError, ValueError, subprocess.SubprocessError) as error:
                        with self.lock:
                            self.rows, self.frames, self.status, self.error = [], {}, "unavailable", str(error)
                        self.stop.wait(2)
                        break
                    captured = time.time()
                    if self.calibration and self.calibration.snapshot()['state'] in ('collecting', 'solving'):
                        self.calibration.observe(rgb, renderer.source)
                        result = dict(origin='live', method='lens_calibration', status='uncertain', pose=None,
                                      candidate_pose=None, confidence=0., latency_ms=0.,
                                      reason=self.calibration.snapshot()['message'])
                    else:
                        if self.live_source:
                            renderer.reload_lens()
                            localizer.lens_profile = renderer.lens
                        result = None
                        if self.references:
                            try:
                                result = self.references.infer(rgb, renderer.lens)
                            except Exception as error:
                                self.references.state = dict(self.references.state, message='Learned matching failed: '+str(error))
                        if result is None:
                            result = localizer.infer(rgb)
                    if self.live_source:
                        result.update(source=renderer.source, device_path=renderer.path,
                                      image_width=int(rgb.shape[1]), image_height=int(rgb.shape[0]))
                    image = io.BytesIO()
                    thumbnail = Image.fromarray(rgb)
                    thumbnail.thumbnail((480, 360))
                    thumbnail.save(image, format="JPEG", quality=85)
                    frames[name] = image.getvalue()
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
            if renderer:
                renderer.close()

    def close(self):
        self.stop.set()
        if self.thread:
            self.thread.join(timeout=10)
