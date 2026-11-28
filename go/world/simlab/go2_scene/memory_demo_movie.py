"""Render the recorded survey, remembered target and deployed Go2 revisit to an MP4."""

import argparse
import base64
import bisect
import hashlib
import io
import json
import sqlite3
import subprocess
import tempfile
from contextlib import closing
from functools import lru_cache
from pathlib import Path

import mujoco
import numpy as np
from PIL import Image, ImageDraw, ImageFont, ImageOps

from .memory_demo_view import recorded_frames
from .memory_packet import media


SIZE = (1280, 720)
FPS = 16
BG = "#101c25"
TEXT = "#eff6f8"
MUTED = "#aec3cb"
MINT = "#83dbcb"
TAN = "#ffb84f"


@lru_cache
def font(size, bold=False):
    for directory, stem in (("/System/Library/Fonts/Supplemental", "Arial"),
                            ("/usr/share/fonts/truetype/dejavu", "DejaVuSans")):
        suffix = (" Bold" if stem == "Arial" else "-Bold") if bold else ""
        path = Path(directory) / (stem + suffix + ".ttf")
        if path.is_file():
            return ImageFont.truetype(str(path), size=size)
    return ImageFont.load_default(size=size)


def label(canvas, xy, value, size=24, color=TEXT, bold=False):
    ImageDraw.Draw(canvas).text(xy, value, font=font(size, bold), fill=color, anchor="lt")


def page(title, section):
    canvas = Image.new("RGB", SIZE, BG)
    label(canvas, (38, 24), "Wendy   /   MuJoCo simulation", 20, MINT, True)
    label(canvas, (38, 63), title, 40, TEXT, True)
    label(canvas, (995, 30), section, 20, MUTED)
    ImageDraw.Draw(canvas).line((38, 124, 1242, 124), fill="#466271", width=1)
    return canvas


def fit(canvas, image, rect):
    x, y, width, height = rect
    fitted = ImageOps.contain(image.convert("RGB"), (width, height), Image.Resampling.LANCZOS)
    canvas.paste(fitted, (x + (width - fitted.width) // 2, y + (height - fitted.height) // 2))


def decoded(uri):
    with Image.open(io.BytesIO(base64.b64decode(uri.split(",", 1)[1]))) as source:
        return source.copy()


def survey_view(frame, target_id):
    fused = Image.alpha_composite(decoded(frame["rgb"]).convert("RGBA"), decoded(frame["mask"]))
    draw = ImageDraw.Draw(fused)
    for box in frame["boxes"]:
        if box["id"] == target_id:
            draw.rectangle(box["bbox"], outline=TAN, width=3)
    return fused.convert("RGB")


def survey_slides(bundle, recall):
    manifest = json.loads((bundle / "capture/frames.json").read_text())
    perception = json.loads((bundle / "semantic/detections/observations.json").read_text())
    database = (bundle / "semantic/room.sqlite").as_uri() + "?mode=ro"
    with closing(sqlite3.connect(database, uri=True)) as db:
        frames = recorded_frames(db, manifest, perception, recall["target_id"])
    shots = {}
    for frame in frames:
        shots.setdefault(frame["t"], {})[frame["camera"]] = frame
    for stamp, cameras in sorted(shots.items()):
        card = page("Survey the room with two cameras", f"Survey    {stamp:.1f} s")
        for x, camera, name in ((38, "go2_front", "Go2 front camera"), (656, "ip_camera", "Fixed IP camera")):
            label(card, (x, 164), name, 25, TEXT, True)
            fit(card, survey_view(cameras[camera], recall["target_id"]), (x, 215, 586, 330))
        label(card, (38, 591), "Grounding DINO detects boxes. SAM 3 segments their visible pixels.", 27, TEXT)
        label(card, (38, 643), "Gold marks the tan floor box when spatial memory assigns its ID.", 22, TAN)
        yield card


def recording_slide(bundle, recall):
    receipt = json.loads((bundle / "recording/receipt.json").read_text())
    corrected = json.loads((bundle / "semantic/localization.json").read_text())
    lookup = json.loads((bundle / "handoff.json").read_text())["lidar_lookup"]
    card = page("Rebuild the surveyed room and recall the box", "Survey replay")
    with Image.open(bundle / "recording/preview.jpg") as image:
        fit(card, image, (38, 156, 690, 442))
    label(card, (38, 630), "MuJoCo reconstruction of recorded LiDAR returns", 22, MUTED)
    label(card, (766, 183), "Survey recording", 29, TEXT, True)
    label(card, (766, 236), f"{receipt['lidar_scans']} LiDAR scans", 26, MINT)
    label(card, (766, 278), f"{corrected['keyframe_count']} registration keyframes", 23)
    label(card, (766, 320), f"{recall['object_count']} remembered objects", 23)
    label(card, (766, 401), "Recalled tan box", 29, TEXT, True)
    x, y, z = recall["position_m"]
    label(card, (766, 454), f"({x:.2f}, {y:.2f}, {z:.2f}) m", 28, TAN)
    label(card, (766, 505), f"Last seen at {recall['last_seen_s']:.1f} s", 23)
    label(card, (766, 545), f"Replayed grid cell is {lookup['state']}.", 23)
    return card


def decision_view(approach, step):
    raw = media(approach, step["frame"], step["frame_sha256"])
    with Image.open(io.BytesIO(raw)) as source:
        image = source.convert("RGB")
    if "box" in step:
        bbox = [value * dim / 1000 for value, dim in zip(step["box"], image.size * 2, strict=True)]
        ImageDraw.Draw(image).rectangle(bbox, outline=TAN, width=2)
    return image


def drive_frames(bundle, scene, recall, report):
    approach = bundle / "approach"
    steps = report["steps"]
    decisions = [decision_view(approach, step) for step in steps]
    decision_times = [step["time_s"] for step in steps]
    policy_name = "Qwen3-VL 4B" if report["model"] == "qwen3-vl:4b-instruct" else report["model"]
    model = mujoco.MjModel.from_xml_path(str(scene))
    data = mujoco.MjData(model)
    camera = mujoco.MjvCamera()
    camera.azimuth, camera.elevation, camera.distance = 110., -29., 3.75
    target = np.array(recall["position_m"])
    with np.load(approach / "trajectory.npz", allow_pickle=False) as archive:
        stamps, poses = archive["times"], archive["qpos"]
    if poses.shape != (len(stamps), model.nq) or len(stamps) < 2 or not np.all(np.diff(stamps) > 0):
        raise ValueError("expected time-ordered recorded Go2 joint positions")
    if len(steps) == 0 or decision_times != sorted(decision_times):
        raise ValueError("expected time-ordered approach decisions")
    # Render the actual stored joint configuration nearest each movie time. Keep
    # the most recent decision exposure on screen until the next exposure arrives.
    nframes = min(len(stamps), 30 * FPS)
    indices = np.linspace(0, len(stamps)-1, nframes).round().astype(int)
    with mujoco.Renderer(model, height=460, width=780) as renderer:
        for i in indices:
            stamp = stamps[i]
            data.qpos[:] = poses[i]
            data.time = stamp
            mujoco.mj_forward(model, data)
            camera.lookat[:] = .78 * poses[i, :3] + .22 * target
            camera.lookat[2] = .27
            renderer.update_scene(data, camera=camera)
            canvas = page("Return to the remembered box", f"Revisit    {stamp:.1f} s")
            label(canvas, (38, 154), "Go2 trajectory in MuJoCo", 23, TEXT, True)
            canvas.paste(Image.fromarray(renderer.render()), (38, 200))
            at = bisect.bisect_right(decision_times, stamp) - 1
            if at < 0:
                label(canvas, (844, 248), "Waiting for the first", 27)
                label(canvas, (844, 293), "camera decision", 27)
            else:
                step = steps[at]
                label(canvas, (844, 154), "Go2 decision frame", 23, TEXT, True)
                fit(canvas, decisions[at], (844, 200, 398, 299))
                label(canvas, (844, 530), step["action"].replace("_", " ").capitalize(), 32, TAN, True)
                source = "Spatial memory" if step.get("source") == "spatial_memory" else policy_name
                label(canvas, (844, 583), source, 22)
                label(canvas, (844, 621), f"Frame at {step['time_s']:.1f} s", 20, MUTED)
            yield canvas


def outcome_slide(bundle, report):
    physical, remote = report["physical"], report["checks"]
    card = page("The Go2 comes to a stop" if physical["stopped"] else "Final Go2 state", "Measured outcome")
    with Image.open(bundle / "approach" / report["final_frame"]) as shot:
        fit(card, shot, (38, 158, 690, 456))
    label(card, (38, 645), "Final Go2 front camera", 22, MUTED)
    label(card, (766, 207), f"{physical['final_clearance_m']:.3f} m", 74, MINT, True)
    label(card, (766, 310), "Final box clearance", 28, TEXT, True)
    label(card, (766, 380), f"Acceptance limit   {physical['threshold_m']:.2f} m", 23)
    label(card, (766, 427), "Box contact   " + ("Yes" if physical["touched_target"] else "None"), 23)
    label(card, (766, 474), "Remote released   " + ("Yes" if remote["remote_released"] else "No"), 23)
    label(card, (766, 545), "Mission passed" if report["passed"] else "Mission failed", 29, TAN, True)
    return card


def render_movie(bundle, scene):
    bundle, scene = Path(bundle).resolve(), Path(scene).resolve()
    report = json.loads((bundle / "approach/report.json").read_text())
    recall = json.loads((bundle / "semantic/recall.json").read_text())
    if hashlib.sha256(scene.read_bytes()).hexdigest() != report["scene_sha256"]:
        raise ValueError("scene differs from the one used for the approach")
    output = bundle / "mission.mp4"
    # ffmpeg writes the MP4 trailer on exit. Publish only after a complete encode.
    with tempfile.TemporaryDirectory(dir=bundle) as tmp:
        movie = Path(tmp) / output.name
        command = ["ffmpeg", "-nostdin", "-loglevel", "error", "-f", "rawvideo",
                   "-pix_fmt", "rgb24", "-video_size", "1280x720", "-framerate", str(FPS),
                   "-i", "pipe:0", "-an", "-c:v", "libx264", "-preset", "fast",
                   "-crf", "21", "-pix_fmt", "yuv420p", "-movflags", "+faststart", str(movie)]
        with subprocess.Popen(command, stdin=subprocess.PIPE) as encoder:
            def emit(frame, count=1):
                raw = frame.tobytes()
                for _ in range(count):
                    encoder.stdin.write(raw)
            try:
                for slide in survey_slides(bundle, recall):
                    emit(slide, FPS)
                emit(recording_slide(bundle, recall), 5*FPS)
                for canvas in drive_frames(bundle, scene, recall, report):
                    emit(canvas)
                emit(outcome_slide(bundle, report), 4*FPS)
            finally:
                encoder.stdin.close()
            if encoder.wait() != 0:
                raise RuntimeError("ffmpeg could not encode mission.mp4")
        movie.replace(output)
    return output


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--bundle", type=Path, required=True)
    parser.add_argument("--scene", type=Path, required=True)
    args = parser.parse_args()
    print(render_movie(args.bundle, args.scene))


if __name__ == "__main__":
    main()
