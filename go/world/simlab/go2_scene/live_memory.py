"""Publish RGB-D frames from a running MuJoCo Go2 route to a queryable room map."""

import argparse
import json
import math
import os
import sys
import tempfile
from pathlib import Path

import mujoco
import numpy as np
from PIL import Image

from .perception_models import DETECTOR_MODEL, SEGMENTER_MODEL
from .perception_observations import Frame, ObjectMap, observe
from .perception_trial import model_factory, read_media
from .spatial_memory import RoomMemory

# The standalone scene capture scripts import their neighbouring modules by name.
sys.path.insert(0, str(Path(__file__).resolve().parent))
from perception_capture import CAMERAS, DURATION, make_sim, save_frame, sha256, step


def bind_session(out, session):
    """Publish the capture settings before the first packet, including on concurrent starts."""
    path = out / "session.json"
    with tempfile.NamedTemporaryFile(dir=out, mode="w") as temp:
        json.dump(session, temp, allow_nan=False, sort_keys=True)
        temp.flush()
        try:
            os.link(temp.name, path)
        except FileExistsError:
            if json.loads(path.read_text()) != session:
                raise ValueError("output directory belongs to a different simulation session") from None


def capture_packet(model, data, renderer, camera, tick, out, models, labels, threshold, objects):
    prefix = Path("frames") / f"{tick:04d}_{camera}"
    final = out / prefix
    if not final.exists():
        # A crash before rename leaves no visible partial packet. A crash between
        # rename and the SQLite commit can be recovered by redelivering this packet.
        with tempfile.TemporaryDirectory(dir=out) as tmp:
            work = Path(tmp) / "packet"
            for name in ("rgb", "depth", "masks"):
                (work / name).mkdir(parents=True)
            source = save_frame(model, data, renderer, camera, tick, work, None)
            encoded, _ = read_media(work, source, "rgb")
            with Image.open(encoded) as image:
                rgb = np.array(image.convert("RGB"))
            encoded, _ = read_media(work, source, "depth")
            depth = np.load(encoded, allow_pickle=False)
            source["rgb"] = (prefix / source["rgb"]).as_posix()
            source["depth"] = (prefix / source["depth"]).as_posix()
            view = Frame(
                camera,
                source["time_s"],
                source["rgb"],
                source["intrinsics"],
                source["world_from_camera"],
                depth,
            )
            observations = []
            for i, detection in enumerate(models.infer(rgb, labels, threshold=threshold)):
                obs = observe(
                    view, detection.label, detection.score, detection.box_xyxy, detection.mask
                )
                if detection.mask is not None:
                    relative = Path("masks") / f"{i}.png"
                    Image.fromarray(np.asarray(detection.mask, dtype=bool)).save(work / relative)
                    obs["mask"] = (prefix / relative).as_posix()
                observations.append(obs)
            packet = {"source": source, "observations": objects.update(observations)}
            (work / "packet.json").write_text(json.dumps(packet, allow_nan=False))
            try:
                work.rename(final)
            except OSError:
                if not final.is_dir():
                    raise
    return json.loads((final / "packet.json").read_text())


def run_live(
    scene,
    out,
    models,
    labels,
    *,
    interval_s=0.5,
    duration_s=DURATION,
    width=640,
    height=360,
    threshold=0.25,
    cameras=CAMERAS,
):
    """Yield (frame ID, newly committed) after every exposure. Repeat a run to resume it."""
    if not 0 <= duration_s <= DURATION or not math.isfinite(interval_s) or interval_s <= 0:
        raise ValueError("duration must be on the Go2 route and interval finite and positive")
    if min(width, height) < 1 or not labels or not all(str(s).strip() for s in labels):
        raise ValueError("image dimensions and detection labels are required")
    if not 0 < threshold <= 1:
        raise ValueError("threshold must be in (0, 1]")
    scene, out = Path(scene).resolve(), Path(out).resolve()
    sim, owner = make_sim(scene)
    model = sim.model
    stride = round(interval_s / model.opt.timestep)
    if stride < 1:
        raise ValueError("sampling interval is shorter than a simulation step")
    (out / "frames").mkdir(parents=True, exist_ok=True)
    scene_digest = sha256(scene)
    policy_digest = sha256(scene.parent / "policy/policy.onnx")
    bind_session(
        out,
        {
            "version": 1,
            "scene": scene_digest,
            "policy": policy_digest,
            "models": models.provenance,
            "labels": list(labels),
            "threshold": threshold,
            "cameras": list(cameras),
            "width": width,
            "height": height,
            "stride_steps": stride,
            "engine": mujoco.__version__,
        },
    )

    objects = ObjectMap()
    sample = mujoco.MjData(model)
    current = 0
    with (
        RoomMemory(out / "room.sqlite", scene_digest, policy_digest) as memory,
        mujoco.Renderer(model, height=height, width=width) as renderer,
    ):
        for tick in range(0, round(duration_s / model.opt.timestep) + 1, stride):
            while current < tick:
                step(sim, owner)
                current += 1
            # mj_step advances qpos after updating derived geometry. Render a
            # recomputed copy so each camera pose agrees with its RGB-D exposure.
            sample.qpos[:] = sim.data.qpos
            sample.time = sim.data.time
            mujoco.mj_forward(model, sample)
            for camera in cameras:
                packet = capture_packet(
                    model, sample, renderer, camera, tick, out, models, labels, threshold, objects
                )
                source = packet["source"]
                added = memory.ingest(out, out, source, packet["observations"])
                yield source["id"], added


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--scene", type=Path, required=True, help="prepared Go2 scene.xml")
    parser.add_argument(
        "--out", type=Path, required=True, help="room.sqlite and frame evidence directory"
    )
    parser.add_argument("--label", required=True, action="append")
    parser.add_argument(
        "--interval", type=float, default=0.5, help="simulation seconds between samples"
    )
    parser.add_argument("--duration", type=float, default=DURATION, help="stop at this simulation time")
    parser.add_argument("--device", default="auto")
    parser.add_argument("--threshold", type=float, default=0.25)
    parser.add_argument("--detector", default=DETECTOR_MODEL)
    parser.add_argument("--segmenter", default=SEGMENTER_MODEL)
    parser.add_argument(
        "--model-factory", help="Python module:callable implementing the model interface"
    )
    args = parser.parse_args()
    models = model_factory(args.model_factory)(args.detector, args.segmenter, args.device)
    for frame, added in run_live(
        args.scene,
        args.out,
        models,
        args.label,
        interval_s=args.interval,
        duration_s=args.duration,
        threshold=args.threshold,
    ):
        print(f"{frame} {'committed' if added else 'already committed'}", flush=True)


if __name__ == "__main__":
    main()
