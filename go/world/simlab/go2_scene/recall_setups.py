"""Render ten box placements and record detector boxes and independent range scans for Go2 recall tests."""

import argparse
import json
import math
from pathlib import Path

import mujoco
import numpy as np

from .perception_models import DETECTOR_MODEL, GroundingDinoDetector


# (box x/y, viewing distance, heading, horizontal offset in view), in metres and degrees.
SETUPS = [
    ((1.4, -.8), 1.6, 0, -7), ((2.2, -.7), 2.0, 32, 8),
    ((1.5, -.65), 1.8, 135, 0), ((3.1, -.8), 2.3, -18, 5),
    ((.2, -.5), 1.7, 175, -8), ((2.1, -.95), 1.6, -48, 6),
    ((1.7, -.1), 1.8, 78, -6), ((2.7, -.5), 1.5, 110, 8),
    ((.4, -.6), 1.9, -145, -4), ((2.4, -.6), 1.7, -100, 0),
]


def capture(scene, detector, setup):
    xy, distance, angle, offset = setup
    spec = mujoco.MjSpec.from_file(str(scene))
    for name in ("case2", "caseband2"):
        geom = spec.geom(name)
        geom.pos = [*xy, geom.pos[2]]
    camera = spec.camera("go2_front")
    camera.pos = [.32715, -.00003, .04297]
    camera.alt.type = mujoco.mjtOrientation.mjORIENTATION_QUAT
    camera.quat = [.5, .5, -.5, -.5]  # optical forward +X, image right -Y
    camera.fovy = math.degrees(2 * math.atan(360 / 863.73849))
    model = spec.compile()
    data = mujoco.MjData(model)
    angle, yaw = math.radians(angle), math.radians(angle + offset)
    origin = np.array(xy) - distance * np.array([math.cos(angle), math.sin(angle)])
    data.qpos[:7] = [*origin, .34, math.cos(yaw/2), 0, 0, math.sin(yaw/2)]
    mujoco.mj_forward(model, data)
    optical_forward = -data.cam_xmat[camera.id].reshape(3, 3)[:, 2]
    np.testing.assert_allclose(optical_forward, [math.cos(yaw), math.sin(yaw), 0], atol=1e-6)
    with mujoco.Renderer(model, height=360, width=640) as renderer:
        renderer.update_scene(data, camera="go2_front")
        rgb = renderer.render()
    detections = detector.detect(rgb, ["tan cardboard box on the floor"], .25)
    boxes = [[x1/640, y1/360, (x2-x1)/640, (y2-y1)/360]
             for detection in detections for x1, y1, x2, y2 in [detection.box_xyxy]]
    # Sample rays from a distinct LiDAR origin. Keep the surrounding background
    # rays as well as returns through the box; never filter by object identity.
    az, el = np.meshgrid(np.deg2rad(np.arange(-40, 41, 3)) + yaw,
                         np.deg2rad(np.arange(-16, 21, 3)))
    rays = np.stack([np.cos(el)*np.cos(az), np.cos(el)*np.sin(az), np.sin(el)], axis=-1).reshape(-1, 3)
    start = np.array([*(origin + .30*np.array([math.cos(yaw), math.sin(yaw)])), .40])
    ranges = np.zeros(len(rays))
    geom_ids = np.zeros(len(rays), dtype=np.int32)
    mujoco.mj_multiRay(model, data, start, rays.ravel(), None, True, model.body("base").id,
                       geom_ids, ranges, None, len(rays), 6.)
    valid = ranges > 0
    points = start + rays[valid] * ranges[valid, None]
    return dict(boxes=np.round(boxes, 6).tolist(), origin=origin.round(6).tolist(), yaw=yaw,
                points=points.round(3).tolist(), center=xy, half=model.geom("case2").size[:2].tolist())


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--scene", required=True, type=Path)
    parser.add_argument("--out", required=True, type=Path)
    args = parser.parse_args()
    detector = GroundingDinoDetector(DETECTOR_MODEL, "cpu")
    rows = []
    for i, setup in enumerate(SETUPS):
        rows.append(capture(args.scene.resolve(), detector, setup))
        print(f"Captured setup {i+1}: {len(rows[-1]['boxes'])} candidates", flush=True)
    encoded = [json.dumps(row, separators=(",", ":"), allow_nan=False) for row in rows]
    args.out.write_text("[\n" + ",\n".join(encoded) + "\n]\n")


if __name__ == "__main__":
    main()
