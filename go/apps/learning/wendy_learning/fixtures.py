"""Procedural sensor fixtures. All examples are simulation, never physical evidence."""

import base64
import io
import wave

import numpy as np

from .contracts import SCHEMA, SPLITS, Task
from .features import acoustic_descriptor, dynamics_descriptor, image_descriptor, lidar_residuals, tactile_descriptor


TITLES = {
    "room-localization": "Match a scan to a room",
    "object-state": "Check whether a drawer closed",
    "acoustic-state": "Recognize a running pump",
    "normal-operation": "Spot an abnormal motor load",
    "local-dynamics": "Calibrate a tool's motion",
    "contact-state": "Detect sliding contact",
}


def ranges(pose):
    """Ray intersections with a 6 x 4 m rectangular room, repeated over five rings."""
    x, y, yaw = pose
    angles = np.tile(np.linspace(-np.pi, np.pi, 72, endpoint=False), 5) + yaw
    dx, dy = np.cos(angles), np.sin(angles)
    tx = np.where(dx >= 0, 6 - x, -x) / np.where(np.abs(dx) < 1e-8, 1e-8, dx)
    ty = np.where(dy >= 0, 4 - y, -y) / np.where(np.abs(dy) < 1e-8, 1e-8, dy)
    return np.minimum(np.abs(tx), np.abs(ty))


def extract(family, media):
    """The same transform is used for training fixtures and subsequent observations."""
    if family == "room-localization":
        values, names = lidar_residuals(media["ranges_m"], media["candidate_ranges_m"])
        return values, names, "wendy.lidar-residuals.v1"
    if family == "object-state":
        return image_descriptor(base64.b64decode(media["jpeg_base64"], validate=True))
    if family == "acoustic-state":
        return acoustic_descriptor(base64.b64decode(media["wav_base64"], validate=True))
    if family == "contact-state":
        return tactile_descriptor(media["samples"], media["timestamps_ns"], media["channels"], media["units"])
    if family == "local-dynamics":
        return dynamics_descriptor(media["state"], media["action"], ["joint_x", "joint_y"], ["delta_x", "delta_y"])
    return np.array([media["speed_rpm"], media["current_a"], media["vibration_mm_s"]]), ["speed_rpm", "current_a", "vibration_mm_s"], "wendy.motor-load.v1"


def sensor_example(family, rng, index, split):
    positive = index % 2 == 1
    if family == "room-localization":
        pose = np.array([rng.uniform(1, 5), rng.uniform(1, 3), rng.uniform(-np.pi, np.pi)])
        observed = ranges(pose) + rng.normal(0, .01, 360)
        observed[rng.random(360) < .05] = 0
        candidates = [ranges(pose + offset) for offset in ([0, 0, 0], [.45, .2, .12], [-.4, .3, -.12], [.2, -.4, .3])]
        order = rng.permutation(4)
        media = {"ranges_m": observed.tolist(), "candidate_ranges_m": np.array(candidates)[order].tolist()}
        target = (order == 0).tolist()
    elif family == "object-state":
        from PIL import Image, ImageDraw
        image = Image.new("RGB", (64, 64), (100 + int(rng.integers(-8, 9)), 100, 95))
        draw = ImageDraw.Draw(image)
        draw.rectangle((8, 12, 56, 55), fill=(65, 50, 35))
        top = 14 if positive else 34
        draw.rectangle((10, top, 54, 53), fill=(175 + int(rng.integers(-10, 11)), 145, 110))
        draw.rectangle((26, top + 8, 38, top + 11), fill=(30, 30, 30))
        out = io.BytesIO()
        image.save(out, format="JPEG", quality=85)
        media, target = {"jpeg_base64": base64.b64encode(out.getvalue()).decode()}, "closed" if positive else "open"
    elif family == "acoustic-state":
        t = np.arange(4000) / 16000.
        pcm = rng.normal(0, .006, len(t))
        if positive:
            frequency = rng.uniform(295, 305)
            pcm += .15 * np.sin(2 * np.pi * frequency * t) + .05 * np.sin(2 * np.pi * 2 * frequency * t)
        out = io.BytesIO()
        with wave.open(out, "wb") as wav:
            wav.setparams((1, 2, 16000, 0, "NONE", "not compressed"))
            wav.writeframes((pcm * 32767).astype("<i2").tobytes())
        media, target = {"wav_base64": base64.b64encode(out.getvalue()).decode()}, "running" if positive else "idle"
    elif family == "normal-operation":
        speed = rng.uniform(900, 1100)
        anomalous = split != "train" and index % 4 == 0
        media = {"speed_rpm": speed, "current_a": speed / 1000 + rng.normal(0, .02) + (1.2 if anomalous else 0),
                 "vibration_mm_s": speed / 2000 + rng.normal(0, .01) + (.8 if anomalous else 0)}
        target = "anomaly" if anomalous else "normal"
    elif family == "local-dynamics":
        state, action = rng.uniform(-.2, .2, 2), rng.uniform(-.02, .02, 2)
        media = {"state": state.tolist(), "action": action.tolist()}
        # A known fixture Jacobian provides labels independently of the fitted model.
        target = (np.array([[.7, -.2], [.1, .9]]) @ action + .003 * state).tolist()
    else:
        t = np.arange(32) / 500.
        normal = 3 + rng.normal(0, .02, len(t))
        shear = .3 + rng.normal(0, .01, len(t))
        if positive:
            shear += .35 * np.sin(2 * np.pi * rng.uniform(65, 75) * t)
        media = {"samples": np.column_stack((normal, shear)).tolist(), "timestamps_ns": (np.arange(32) * 2_000_000).tolist(),
                 "channels": ["normal_force", "shear_force"], "units": ["N", "N"]}
        target = "slip" if positive else "stick"
    return {"schema": SCHEMA + ".fixture-media", "domain": "simulation", "family": family, **media}, target


def examples(family, seed=7, samples=32):
    rng = np.random.default_rng(seed)
    for split in SPLITS:
        for i in range(samples * (2 if split == "train" else 1)):
            media, target = sensor_example(family, rng, i, split)
            yield split, i, media, target


def task(family, names, version, run_id, room=None):
    classes = {"object-state": ["open", "closed"], "acoustic-state": ["idle", "running"], "contact-state": ["stick", "slip"]}.get(family, [])
    site = (room or {}).get("site", {})
    scope = {"room": site.get("id", "demo-room"), "geometry": site.get("modelRevision", "rectangle-6x4-v1"),
             "sensor": "fixture-sensor-v1", "fixture": "procedural-v1"}
    return Task.parse({"schema": SCHEMA, "id": f"demo/{run_id}/{family}", "family": family,
                       "feature_names": names, "feature_version": version, "scope": scope, "domain": "simulation",
                       "outputs": ["delta_x", "delta_y"] if family == "local-dynamics" else ["state"],
                       "units": ["m", "m"] if family == "local-dynamics" else [""], "classes": classes,
                       **({"positive_class": classes[-1]} if classes else {})})


def gate(family):
    value = {"min_samples": 16, "min_groups": 2, "min_coverage": .8, "max_latency_ms": 20.}
    if family == "local-dynamics":
        value["max_rmse"] = [.001, .001]
    elif family == "normal-operation":
        value.update(max_false_alarm_rate=.15, max_miss_rate=.1)
    else:
        value["min_accuracy"] = .95
        if family != "room-localization":
            value["max_false_positive_rate"] = .05
    return value
