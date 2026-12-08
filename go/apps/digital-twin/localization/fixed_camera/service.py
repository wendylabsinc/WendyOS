"""Read-only RGB pose estimates for one camera in one imported room."""
import base64
import functools
import hashlib
import io
import json
import math
import os
import threading
import time
from http.client import HTTPConnection, HTTPException
from http.server import SimpleHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from urllib.parse import urlsplit
from urllib.error import HTTPError
from urllib.request import urlopen
from uuid import UUID

import numpy as np
import onnxruntime as ort
from PIL import Image

MAX_AGE = 10.0
MAX_FRAME_ENVELOPE = 12 << 20  # 8 MiB SensorLink JPEG, base64 and capture metadata


class Unavailable(ValueError):
    """The current frame cannot be used for a pose estimate."""


class Unverified(ValueError):
    def __init__(self, code, reason):
        super().__init__(reason)
        self.code = code


def image_support(image):
    """Look for two-dimensional detail distributed across a small grayscale thumbnail."""
    gray = np.asarray(image.convert("L").resize((64, 48), Image.Resampling.BOX), dtype=np.float32)
    gy, gx = np.gradient(gray)
    def tiles(a):
        return a.reshape(4, 12, 4, 16).mean(axis=(1, 3))
    xx, yy, xy = tiles(gx*gx), tiles(gy*gy), tiles(gx*gy)
    least_energy = .5 * (xx + yy - np.hypot(xx - yy, 2 * xy))
    ys, xs = np.where(least_energy >= 9)  # 3 grayscale levels/pixel RMS on both axes
    if len(xs) < 4 or len(set(xs)) < 2 or len(set(ys)) < 2:
        raise Unverified("insufficient_image_detail", "Too few parts of the image have distinctive structure.")
    # A highly periodic wall can contain corners in every tile. Compare whole
    # overlapping strips, including reversed contrast on alternating repeats.
    for plane in (gray, gray.T):
        for offset in range(4, plane.shape[0]//2 + 1):
            first, second = plane[:-offset], plane[offset:]
            a, b = first-first.mean(), second-second.mean()
            energy = np.linalg.norm(a) * np.linalg.norm(b)
            if energy and abs(float(np.sum(a*b))) >= .98 * energy:
                raise Unverified("insufficient_image_detail", "The view is dominated by a repeating pattern.")


def scan_support(row):
    # These are the consensus gates and rejection reasons in SiteLocalization.cpp.
    measured = row.get("calibration_verified") is True
    minimum, fraction = (12, .4) if measured else (8, .25)
    method = row.get("method")
    if method not in ("aliked_lightglue_gaussian_pnp", "learned_real_landmarks_pnp"):
        raise Unverified("insufficient_scan_matches", "Waiting for image matches to the saved room.")
    matches, inliers = row.get("matches"), row.get("inliers")
    if type(matches) is not int or type(inliers) is not int or not 0 <= inliers <= matches:
        raise Unverified("insufficient_scan_matches", "Too few distinct room landmarks agree on this view.")
    reason = row.get("solver_reason")
    if row.get("status") == "uncertain" and row.get("reason") == "Multiple reference views give conflicting poses.":
        raise Unverified("conflicting_references", "Different views of the room give conflicting camera positions.")
    if inliers < minimum or inliers < fraction * matches:
        raw, depth = row.get("raw_matches"), row.get("depth_matches")
        if reason == 1 and type(raw) is int and type(depth) is int and raw >= minimum and 0 <= depth < minimum:
            raise Unverified("insufficient_scan_depth", f"{raw} image features matched, but only {depth} have reliable depth in the scan.")
        detail = ("No room landmarks matched reliably." if not inliers else
                  f"Only {inliers} of {matches} landmark matches agreed on the camera position.")
        raise Unverified("insufficient_scan_matches", detail + " Aim across the room with a doorway and furniture in view.")
    quality = dict(method=method, distinct_matches=row["matches"], geometric_inliers=row["inliers"],
                   minimum_inliers=minimum)
    if row.get("status") == "estimated" and reason == 0:
        return dict(quality, support="solved_geometry")
    reasons = {
        3: ("insufficient_image_coverage", "The matching landmarks cover too little of the image."),
        4: ("lens_fit_failed", "The matching landmarks could not establish the camera lens parameters."),
        5: ("held_out_geometry_failed", f"{inliers} of {matches} landmarks agreed on a candidate pose, but it failed validation on held-out landmarks."),
        6: ("geometry_solver_failed", "The room geometry solver could not fit this view."),
        7: ("insufficient_depth_variation", "The matching landmarks are at too similar a depth to estimate the lens."),
        8: ("ambiguous_camera_distance", "Different camera distances fit the matching room landmarks."),
        9: ("uncertain_camera_position", "The room landmarks and lens fit do not constrain the camera position precisely enough."),
    }
    if reason in reasons:
        raise Unverified(*reasons[reason])
    raise Unverified("ambiguous_geometry", "The room scan does not corroborate this camera view.")


def verify_geometry(row, pose):
    # Use the same agreement tolerance as the Gaussian reference matcher. The
    # model axes are exported in display coordinates; House returns site axes.
    transform = np.asarray(row.get("world_from_camera"), dtype=float)
    if transform.shape != (4, 4) or not np.isfinite(transform).all():
        raise Unverified("ambiguous_geometry", "The matched camera transform is unavailable.")
    rotation = transform[:3, :3]
    if not np.allclose(rotation.T @ rotation, np.eye(3), atol=1e-3) or np.linalg.det(rotation) <= 0:
        raise Unverified("ambiguous_geometry", "The matched camera orientation is invalid.")
    basis = np.column_stack([display(axis) for axis in transform[:3, :3].T])
    model = np.column_stack([pose[key] for key in ("right","down","forward")])
    angle = math.degrees(math.acos(np.clip((np.trace(basis.T @ model)-1)/2, -1, 1)))
    distance = np.linalg.norm(np.asarray(display(transform[:3, 3])) - pose["position_m"])
    if distance >= .4 or angle >= 15:
        raise Unverified("pose_disagreement", "The image model and room landmarks place the camera differently.")
    return dict(position_difference_m=float(distance), rotation_difference_deg=angle)


def unit(vector):
    length = np.linalg.norm(vector)
    if not np.isfinite(length) or length < 1e-6:
        raise Unavailable("The model returned an indeterminate rotation.")
    return vector / length


def rotation(head):
    right = unit(head[3:6])
    down = unit(head[6:] - right * np.dot(right, head[6:]))
    return np.column_stack((right, down, np.cross(right, down)))


def display(vector):
    x, y, z = vector
    return [float(x), float(-z), float(y)]


def decode_pose(heads, floor):
    if heads.shape != (3, 9) or not np.isfinite(heads).all():
        raise Unavailable("The model returned an invalid pose.")
    average = heads.mean(axis=0)
    position = average[:3]
    basis = rotation(average)
    right, down, forward = basis.T
    horizontal = np.cross(forward, [0, 1, 0])
    heading = roll = None
    if np.linalg.norm(horizontal) > 1e-5:
        level_right = unit(horizontal)
        level_down = np.cross(forward, level_right)
        heading = math.degrees(math.atan2(-forward[2], forward[0]))
        roll = math.degrees(math.atan2(np.dot(right, level_down), np.dot(right, level_right)))
    angles = [math.degrees(math.acos(np.clip((np.sum(rotation(head)*basis)-1)/2, -1, 1))) for head in heads]
    return dict(position_m=display(position), right=display(right), down=display(down), forward=display(forward),
                height_above_floor_m=float(position[1]-floor), heading_deg=heading, roll_deg=roll,
                pitch_deg=math.degrees(math.asin(np.clip(forward[1], -1, 1))),
                head_spread_m=float(np.sqrt(np.mean(np.sum((heads[:, :3]-position)**2, axis=1)))),
                head_spread_deg=float(np.sqrt(np.mean(np.square(angles)))))


def ml_display_calibration(meta, camera, outputs):
    calibration = meta.get("display_calibration")
    if not isinstance(calibration, dict) or calibration.get("schema") != "wendy.camera-ml-display.v1":
        return None
    expected = {key: meta.get(key) for key in ("model_sha256", "archive_sha256", "bank_sha256", "frame")}
    expected.update(room_sha256=camera.get("room_sha256"), camera=camera.get("id"), source=camera.get("source"))
    if any(not isinstance(value, str) or not value or calibration.get(key) != value for key, value in expected.items()):
        return None
    if not {"heads", "room_similarity"}.issubset(outputs):
        return None
    limits = [calibration.get(key) for key in ("min_room_similarity", "max_head_spread_m", "max_head_spread_deg")]
    if any(type(value) not in (int, float) or not math.isfinite(value) for value in limits):
        return None
    if not (-1 <= limits[0] <= 1 and limits[1] > 0 and 0 < limits[2] <= 180):
        return None
    samples, tiles = calibration.get("validation_samples"), calibration.get("validation_tiles")
    if type(samples) is not int or type(tiles) is not int or not 2 <= tiles <= samples:
        return None
    return calibration


def check_age(captured_at, deadline, now):
    if not math.isfinite(captured_at) or not 0 <= now-captured_at < deadline <= MAX_AGE:
        raise Unavailable("Waiting for a fresh camera frame.")


def select_frame(snapshot, camera, meta, now, allow_calibration=False):
    site = snapshot.get("site") or {}
    if (site.get("coordinate_frame") != meta["frame"] or site.get("model_sha256") != camera["room_sha256"]
            or site.get("archive_sha256") != meta["archive_sha256"]):
        raise Unavailable("The active room differs from the training room.")
    atomic = snapshot.get("live_capture")
    preview_capture = atomic if allow_calibration else None
    if (preview_capture is None and snapshot.get("status") != "ready") or snapshot.get("live") is not True:
        raise Unavailable("The live camera feed is unavailable.")
    if not allow_calibration and (snapshot.get("calibration") or {}).get("state") in ("collecting", "solving"):
        raise Unavailable("Lens calibration is in progress.")
    records = [preview_capture] if preview_capture is not None else snapshot.get("cameras", [])
    rows = [r for r in records if isinstance(r,dict) and r.get("id") == camera["id"] and r.get("source") == camera["source"]]
    if len(rows) != 1:
        raise Unavailable("Waiting for the paired camera.")
    row = rows[0]
    if (row.get("origin") != "live" or row.get("status") == "stale" or row.get("frame") != meta["frame"]
            or not row.get("run_id") or type(row.get("sequence")) is not int or row["sequence"] < 0):
        raise Unavailable("Waiting for a live frame in the training room.")
    deadline = min(MAX_AGE, float(snapshot["max_frame_age_seconds"]))
    captured = float(row["captured_at"])
    check_age(captured, deadline, now)
    if atomic is not None and preview_capture is None:
        if (any(row.get(k) != atomic.get(k) for k in ("id", "source", "frame", "run_id", "origin"))
                or type(atomic.get("sequence")) is not int or row["sequence"] > atomic["sequence"]
                or captured > atomic["captured_at"]
                or row["sequence"] == atomic["sequence"] and captured != atomic["captured_at"]):
            raise Unavailable("Waiting for room matches from the active camera.")
    if not allow_calibration and row.get("method") == "lens_calibration":
        raise Unavailable("Waiting for room matches after calibration.")
    data = row.get("preview", "") if preview_capture is not None else snapshot.get("images", {}).get(camera["id"], "")
    limit = MAX_FRAME_ENVELOPE if preview_capture is not None else 2_000_000
    if not data.startswith("data:image/jpeg;base64,") or len(data) > limit:
        raise Unavailable("The camera preview is unavailable.")
    profile = row.get("lens_profile")
    if not isinstance(profile, dict) or profile.get("source") != camera["source"]:
        profile = None
    lens = dict(width=row.get("image_width"), height=row.get("image_height"),
                measured=bool(row.get("calibration_verified") or profile),
                profile=profile, nominal_horizontal_fov_deg=row.get("nominal_horizontal_fov_deg"))
    return (row["run_id"], row["sequence"], captured), deadline, data, lens, row


class Predictor:
    def __init__(self, path, vision_url):
        self.meta = json.loads((path / "pose-model.json").read_text())
        model = (path / "pose.onnx").read_bytes()
        if hashlib.sha256(model).hexdigest() != self.meta["model_sha256"]:
            raise ValueError("Pose model digest mismatch")
        self.camera = json.loads((path / "camera.json").read_text())
        if self.camera.get("display_pose_mode", "corroborated") not in ("corroborated", "ml_only"):
            raise ValueError("Invalid fixed-camera display pose mode")
        if urlsplit(vision_url).hostname not in ("127.0.0.1", "localhost", "::1"):
            raise ValueError("The House feed must be a loopback URL")
        self.url = vision_url
        url = urlsplit(vision_url)
        self.preview_url = url._replace(path=url.path.rstrip("/") + "/frame").geturl()
        self.preview_retry_at = 0.0
        opts = ort.SessionOptions()
        opts.intra_op_num_threads = 2
        opts.inter_op_num_threads = 1
        self.model = ort.InferenceSession(model, opts, providers=["CPUExecutionProvider"])
        self.display_calibration = ml_display_calibration(
            self.meta, self.camera, {output.name for output in self.model.get_outputs()})
        self.display_key = self.display_result = None
        self.lock = threading.Lock()
        self.people_lock = threading.Lock()
        self.people_key = None
        self.cached_key = self.cached_pose = self.cached_people = None
        self.detector = self.floor_projection = None
        weights = path / "people" / "movenet.onnx"
        if weights.is_file():
            from model.people.pose import PoseDetector
            from model.people.people_projection import FloorProjection
            room = json.loads((path.parent / "viewer" / "room.json").read_text())
            if room["model_sha256"] != self.camera["room_sha256"] or room["coordinate_frame"] != self.meta["frame"]:
                raise ValueError("Floor mesh and camera model differ")
            self.floor_projection = FloorProjection(room)
            self.detector = PoseDetector(weights)

    def snapshot(self, allow_calibration=False):
        endpoint = self.url
        if allow_calibration and time.monotonic() >= self.preview_retry_at:
            endpoint = self.preview_url
        try:
            upstream = urlopen(endpoint, timeout=4)
        except HTTPError as exc:
            if endpoint == self.url or exc.code != 404:
                raise
            exc.close()
            # Older House installations only expose the combined vision snapshot.
            self.preview_retry_at = time.monotonic() + 60
            upstream = urlopen(self.url, timeout=4)
        with upstream:
            limit = MAX_FRAME_ENVELOPE if allow_calibration else 4_000_000
            raw = upstream.read(limit + 1)
            if len(raw) > limit:
                raise Unavailable("The camera response exceeds the frame size limit.")
            snapshot = json.loads(raw)
        sample = select_frame(snapshot, self.camera, self.meta, time.time(), allow_calibration)
        return sample, snapshot.get("live_capture") is not None

    def frame(self, allow_calibration=False):
        # New House servers publish each identity/JPEG in one record. Older
        # versions read metadata and pixels separately: verify those twice.
        first, atomic = self.snapshot(allow_calibration)
        for _ in range(2):
            if atomic:
                return first
            second, atomic = self.snapshot(allow_calibration)
            if second == first or atomic:
                return second
            first = second
        raise Unavailable("A new camera frame is arriving.")

    def observation(self, key, deadline):
        return dict(camera=self.camera["id"], source=self.camera["source"], frame=self.meta["frame"],
                    room_sha256=self.camera["room_sha256"], run_id=key[0], sequence=key[1],
                    captured_at=key[2], expires_at=key[2]+deadline)

    def preview(self):
        key, deadline, data, _, row = self.frame(allow_calibration=True)
        check_age(key[2], deadline, time.time())
        result = dict(status="observing", preview=data, **self.observation(key, deadline))
        source_hash = row.get("source_jpeg_sha256")
        if isinstance(source_hash, str) and len(source_hash) == 64 and all(c in "0123456789abcdef" for c in source_hash):
            result["source_jpeg_sha256"] = source_hash
        return result

    def model_input(self, jpeg, *, thumbnail=False):
        with Image.open(io.BytesIO(jpeg)) as image:
            if image.format != "JPEG" or max(image.size) > (4096 if thumbnail else 2048):
                raise Unavailable("The camera preview has an unsupported format.")
            w, h = self.meta["image_size"]
            if abs(image.width/image.height - w/h) > .02:
                raise Unavailable("The preview aspect ratio differs from training.")
            image_support(image)
            image = image.convert("RGB")
            rgb = np.asarray(image.resize((w, h), Image.Resampling.LANCZOS), dtype=np.float32)
            preview = None
            if thumbnail:
                # The full source travels on the dedicated camera feed. This
                # smaller copy ties the pose response to the analyzed exposure.
                image.thumbnail((480, 360))
                encoded = io.BytesIO()
                image.save(encoded, format="JPEG", quality=80)
                preview = "data:image/jpeg;base64," + base64.b64encode(encoded.getvalue()).decode("ascii")
        if rgb.std(axis=(0, 1)).max() < 2:
            raise Unverified("insufficient_image_detail", "The frame has too little visible detail.")
        return rgb.transpose(2, 0, 1)[None], preview

    def infer(self, jpeg):
        rgb, _ = self.model_input(jpeg)
        started = time.monotonic()
        heads = self.model.run(["heads"], {"rgb": rgb})[0][0]
        return dict(**decode_pose(heads, self.meta["floor"]), inference_ms=1000*(time.monotonic()-started))

    def ml_display_result(self, jpeg):
        if self.display_calibration is None:
            raise Unverified("ml_calibration_unavailable", "This model has no matching confidence calibration for the selected camera and room.")
        rgb, preview = self.model_input(jpeg, thumbnail=True)
        started = time.monotonic()
        heads, similarity = self.model.run(["heads", "room_similarity"], {"rgb": rgb})
        similarity = np.asarray(similarity)
        if similarity.shape != (1,) or not np.isfinite(similarity).all():
            raise Unverified("ml_result_invalid", "The model could not establish how well this view matches the training room.")
        score = float(similarity[0])
        if not -1.00001 <= score <= 1.00001 or np.shape(heads) != (1, 3, 9):
            raise Unverified("ml_result_invalid", "The model returned invalid pose or room-similarity data.")
        calibration = self.display_calibration
        if score < calibration["min_room_similarity"]:
            raise Unverified("ml_room_similarity_low", "The camera view is too different from the model's training views of this room.")
        try:
            pose = decode_pose(heads[0], self.meta["floor"])
        except Unavailable as exc:
            raise Unverified("ml_result_invalid", str(exc)) from exc
        if (pose["head_spread_m"] > calibration["max_head_spread_m"]
                or pose["head_spread_deg"] > calibration["max_head_spread_deg"]):
            raise Unverified("ml_pose_uncertain", "The model's pose estimates disagree beyond the limits measured on held-out views.")
        pose["inference_ms"] = 1000 * (time.monotonic() - started)
        quality = dict(method="rgb_pose_regression", room_similarity=score,
                       min_room_similarity=calibration["min_room_similarity"],
                       max_head_spread_m=calibration["max_head_spread_m"], max_head_spread_deg=calibration["max_head_spread_deg"])
        return dict(status="estimate", pose=pose, preview=preview, quality=quality,
                    pose_model_sha256=self.meta["model_sha256"], physical_accuracy_measured=False)

    def display_estimate(self):
        key, deadline, data, _, row = self.frame(allow_calibration=True)
        if row.get("status") != "observing" or row.get("preview") != data:
            raise Unavailable("Waiting for a frame from the selected camera's live owner.")
        jpeg = base64.b64decode(data.split(",", 1)[1], validate=True)
        digest = hashlib.sha256(jpeg).hexdigest()
        if "source_jpeg_sha256" in row and row["source_jpeg_sha256"] != digest:
            raise Unavailable("The camera image differs from the original capture.")
        with self.lock:
            if self.display_key != (key, digest):
                try:
                    result = self.ml_display_result(jpeg)
                except Unverified as exc:
                    result = dict(status="unverified", reason_code=exc.code, reason=str(exc))
                self.display_key, self.display_result = (key, digest), result
            result = self.display_result
        check_age(key[2], deadline, time.time())
        return dict(**result, pose_mode="ml_only", input_jpeg_sha256=digest, **self.observation(key, deadline))

    def estimate(self, people=False):
        if not people and self.camera.get("display_pose_mode") == "ml_only":
            return self.display_estimate()
        key, deadline, data, lens, row = self.frame()
        try:
            quality = scan_support(row)
            with self.lock:
                if (key, data, lens) != self.cached_key:
                    jpeg = base64.b64decode(data.split(",", 1)[1], validate=True)
                    pose = self.infer(jpeg)
                    self.cached_jpeg, self.cached_pose, self.cached_key = jpeg, pose, (key, data, lens)
                jpeg, pose = self.cached_jpeg, self.cached_pose
            quality.update(verify_geometry(row, pose))
        except Unverified as exc:
            check_age(key[2], deadline, time.time())
            quality = {name: row[name] for name in ("method", "matches", "inliers", "solver_reason") if name in row}
            return dict(status="unverified", reason_code=exc.code, reason=str(exc), quality=quality,
                        **self.observation(key, deadline))
        if people:
            if self.detector is None:
                raise Unavailable("The people model is unavailable.")
            # Keep slower person inference outside the pose cache and preview path.
            with self.people_lock:
                if self.people_key != (key, data, lens):
                    pred = self.detector.infer(jpeg)
                    try:
                        positions, source = self.floor_projection.positions(pose, pred, lens)
                    except ValueError as exc:
                        raise Unavailable(str(exc)) from exc
                    self.cached_people = dict(status="observing", positions=positions,
                                              detections=len(pred["detections"]), lens_source=source)
                    self.people_key = (key, data, lens)
                result = self.cached_people.copy()
        else:
            result = dict(status="estimate", pose_model_sha256=self.meta["model_sha256"],
                          preview=data, pose=pose, physical_accuracy_measured=False)
        check_age(key[2], deadline, time.time())
        return dict(**result, quality=quality, **self.observation(key, deadline))


class Handler(SimpleHTTPRequestHandler):
    def end_headers(self):
        self.send_header("Cache-Control", "no-store")
        self.send_header("X-Content-Type-Options", "nosniff")
        super().end_headers()

    def list_directory(self, path):
        self.send_error(404)

    def do_POST(self):
        host = self.headers.get("Host", "")
        if (urlsplit("//" + host).hostname not in ("localhost", "127.0.0.1", "::1")
                or self.headers.get("Origin") != "http://" + host):
            return self.send_error(403)
        paths = {"/api/go2/registration": "go2/registration", "/api/go2/control": "go2/control"}
        if self.path not in paths:
            return self.send_error(404)
        length = self.headers.get("Content-Length", "")
        if self.headers.get_content_type() != "application/json" or not length.isdecimal() or not 0 < int(length) <= 4096:
            return self.send_error(400)
        twin = HTTPConnection("127.0.0.1", 8791, timeout=10)
        try:
            room = UUID(self.server.predictor.meta["frame"].split("/", 1)[0])
            twin.request("POST", f"/v1/rooms/{room}/" + paths[self.path], self.rfile.read(int(length)),
                         {"Content-Type": "application/json"})
            with twin.getresponse() as response:
                raw = response.read((64 << 10) + 1)
                if len(raw) > (64 << 10) or response.headers.get_content_type() != "application/json":
                    raise ValueError("Invalid twin response")
                self.reply_json(response.status, json.loads(raw))
        except (HTTPException, OSError, ValueError):
            self.reply_json(503, {"status": "unavailable", "reason": "The digital twin is unavailable."})
        finally:
            twin.close()

    def do_GET(self):
        if urlsplit("//"+self.headers.get("Host", "")).hostname not in ("127.0.0.1", "localhost", "::1"):
            return self.send_error(403)
        reads = {"/api/go2": "go2", "/api/go2/camera": "go2/camera", "/api/people": "localization/people"}
        if self.path in reads:
            # The standalone viewer uses the same room-scoped observations as Bridge.
            twin = HTTPConnection("127.0.0.1", 8791, timeout=7)
            try:
                room = UUID(self.server.predictor.meta["frame"].split("/", 1)[0])
                twin.request("GET", f"/v1/rooms/{room}/" + reads[self.path])
                with twin.getresponse() as response:
                    limit = 3 << 20 if self.path.endswith("/camera") else 64 << 10
                    raw = response.read(limit + 1)
                    if response.status != 200 or len(raw) > limit or response.headers.get_content_type() != "application/json":
                        raise ValueError("Invalid digital twin response")
                    result = json.loads(raw)
                    if not isinstance(result, dict) or (self.path != "/api/people" and result.get("source") != "physical"):
                        raise ValueError("Unexpected observation source")
            except (HTTPException, OSError, ValueError):
                return self.reply_json(503, {"status": "unavailable", "reason": "Room observations unavailable."})
            finally:
                twin.close()
            return self.reply_json(200, result)
        if self.path not in ("/api/pose", "/api/camera-people", "/api/camera/frame"):
            return super().do_GET()
        people = self.path == "/api/camera-people"
        predictor = self.server.predictor
        try:
            result = predictor.preview() if self.path == "/api/camera/frame" else predictor.estimate(people=people)
            status = 200
        except Unavailable as exc:
            result, status = dict(status="unavailable", reason=str(exc)), 503
        except Exception as exc:
            self.log_error("Pose input unavailable (%s)", type(exc).__name__)
            result, status = dict(status="unavailable", reason="The camera frame could not be read."), 503
        result["camera"] = predictor.camera["id"]
        if self.path == "/api/pose":
            result["held_out"] = predictor.meta["validation"]["test"]
        self.reply_json(status, result)

    def reply_json(self, status, result):
        raw = json.dumps(result, allow_nan=False).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)


if __name__ == "__main__":
    root = Path(__file__).resolve().parent
    predictor = Predictor(root/"model", os.environ.get("HOUSE_VISION_URL", "http://127.0.0.1:8956/api/vision"))
    server = ThreadingHTTPServer(("127.0.0.1", int(os.environ.get("POSE_PORT", 8957))),
                                 functools.partial(Handler, directory=str(root/"viewer")))
    server.predictor = predictor
    server.serve_forever()
