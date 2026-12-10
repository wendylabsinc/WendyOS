"""Rendered RGB-D tests without robot assets, simulator truth in the detector,
or a browser. Scene coordinates appear only in fixture setup and assertions.
"""

from concurrent.futures import ThreadPoolExecutor
import math
from pathlib import Path
import sys
import threading
import xml.etree.ElementTree as ET

import mujoco
import numpy as np
import pytest

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from air_ground.perception import RGBDFrame, camera_pose_covariance, detect_beacon, estimated_camera_pose
from air_ground.sensor_camera import SensorRenderer, camera_calibration, capture_snapshot


def fixture_model(*, marked=True, second=False, blocked=False):
    root = ET.Element("mujoco")
    visual = ET.SubElement(root, "visual")
    ET.SubElement(visual, "global", offwidth="320", offheight="240")
    ET.SubElement(visual, "quality", offsamples="4")
    ET.SubElement(visual, "headlight", ambient=".25 .25 .25", diffuse=".6 .6 .6")
    world = ET.SubElement(root, "worldbody")
    ET.SubElement(world, "light", pos="0 0 3", ambient=".15 .15 .15", diffuse=".6 .6 .6")
    ET.SubElement(world, "geom", type="plane", size="4 4 .1", rgba=".2 .3 .2 1")
    ET.SubElement(world, "body", name="cf0", mocap="true", pos="0 0 1.4")
    ET.SubElement(world, "body", name="inspector/base", mocap="true", pos="-.9 0 .34")
    for i, x in enumerate([0., .55] if second else [0.]):
        target = ET.SubElement(world, "body", name=f"fixture_{i}", mocap="true", pos=f"{x} 0 .25")
        ET.SubElement(target, "geom", type="box", size=".15 .15 .25", rgba=".85 .08 .06 1")
        if marked:
            for position, size in (("0 0 .251", ".06 .06 .001"),
                    ("-.151 0 0", ".001 .06 .06"), (".151 0 0", ".001 .06 .06"),
                    ("0 -.151 0", ".06 .001 .06"), ("0 .151 0", ".06 .001 .06")):
                ET.SubElement(target, "geom", type="box", pos=position, size=size,
                              rgba=".95 .95 .95 1", contype="0", conaffinity="0")
    for x, y in ((-.4, .3), (.3, -.35), (.5, .4)):
        ET.SubElement(world, "geom", type="cylinder", pos=f"{x} {y} .06", size=".033 .06", rgba=".9 .05 .04 1")
    if blocked:
        ET.SubElement(world, "geom", type="box", pos="0 0 .8", size=".75 .75 .03", rgba=".2 .25 .4 1")
    model = mujoco.MjModel.from_xml_string(ET.tostring(root, encoding="unicode"))
    data = mujoco.MjData(model)
    data.time = 12.345
    mujoco.mj_forward(model, data)
    return model, data


def capture(model, data, sensor, *, width=160, height=120):
    snapshot = capture_snapshot(model, data, epoch=3, host_unix_ns=1_800_000_000_123_456_789,
                                capture_id="original-exposure-42")
    with SensorRenderer(model, width=width, height=height) as renderer:
        return renderer.render(snapshot, sensor)


def estimate(frame, sensor, offset=(0, 0, 0)):
    position = np.array([0, 0, 1.4] if sensor == "scout" else [-.9, 0, .34])+offset
    return estimated_camera_pose(position, [1, 0, 0, 0], frame.calibration)


@pytest.mark.parametrize("sensor", ["scout", "inspector"])
def test_actual_rendered_marker_with_small_red_clutter(sensor):
    model, data = fixture_model()
    frame = capture(model, data, sensor)
    result = detect_beacon(frame, estimate(frame, sensor), np.diag([.01**2]*3+[.01**2]*3),
                           pose_stamp={"epoch": 3, "simulation_ns": 12_345_000_000})
    assert result["accepted"], result
    assert np.linalg.norm([result["target"]["x"], result["target"]["y"]]) < .025, result
    assert result["quality_score"] > .5
    assert result["observation"]["marker_pixels"] >= 18
    assert result["stamp"]["simulation_ns"] == 12_345_000_000
    assert result["stamp"]["host_unix_ns"] == 1_800_000_000_123_456_789
    assert result["observation"]["capture_id"] == "original-exposure-42"
    assert set(frame.__dict__) == {"rgb", "depth_m", "calibration", "stamp"}
    assert not any("world" in key or "target" in key or "geom" in key for key in frame.calibration)
    assert not frame.rgb.flags.writeable and not frame.depth_m.flags.writeable
    if sensor == "scout":
        # MuJoCo depth is optical Z, not slant range. Top white patch is at .502m.
        assert frame.depth_m[60, 80] == pytest.approx(1.4-.035-.502, abs=.003)


def test_estimator_uses_supplied_estimated_pose_and_reports_its_uncertainty():
    model, data = fixture_model()
    frame = capture(model, data, "scout")
    covariance = np.diag([.01**2]*3+[.005**2]*3)
    original = detect_beacon(frame, estimate(frame, "scout"), covariance)
    shifted = detect_beacon(frame, estimate(frame, "scout", [.4, -.2, 0]), covariance)
    assert original["accepted"] and shifted["accepted"]
    np.testing.assert_allclose([shifted["target"]["x"]-original["target"]["x"],
                               shifted["target"]["y"]-original["target"]["y"]], [.4, -.2], atol=1e-8)
    larger = detect_beacon(frame, estimate(frame, "scout"), covariance*16)
    assert larger["sigma_max_m"] > shifted["sigma_max_m"]
    rejected = detect_beacon(frame, estimate(frame, "scout"), np.eye(6))
    assert not rejected["accepted"] and rejected["reason"] == "insufficient_pose_or_marker_quality"
    mismatch = detect_beacon(frame, estimate(frame, "scout"), covariance,
                             pose_stamp={"epoch": 3, "simulation_ns": 12_000_000_000})
    assert not mismatch["accepted"] and mismatch["reason"] == "pose_capture_time_mismatch"


@pytest.mark.parametrize("options,reason", [({"marked": False}, "insufficient_marker_evidence"),
    ({"blocked": True}, "insufficient_marker_evidence"), ({"second": True}, "ambiguous_multiple_markers")])
def test_unmarked_red_objects_occlusion_and_ambiguous_markers_reject(options, reason):
    model, data = fixture_model(**options)
    frame = capture(model, data, "scout")
    result = detect_beacon(frame, estimate(frame, "scout"), np.eye(6)*1e-4)
    assert not result["accepted"] and result["reason"] == reason, result


def test_depth_missing_or_rgb_removed_cannot_claim_a_target():
    model, data = fixture_model()
    frame = capture(model, data, "scout")
    for rgb, depth in ((np.zeros_like(frame.rgb), frame.depth_m),
                       (frame.rgb, np.full_like(frame.depth_m, np.nan))):
        altered = RGBDFrame(rgb, depth, frame.calibration, frame.stamp)
        result = detect_beacon(altered, estimate(frame, "scout"), np.eye(6)*1e-4)
        assert not result["accepted"]


def test_moved_target_is_recovered_from_new_pixels_without_a_map_lookup():
    model, data = fixture_model()
    index = model.body_mocapid[model.body("fixture_0").id]
    data.mocap_pos[index, :2] = [.27, -.19]
    mujoco.mj_forward(model, data)
    frame = capture(model, data, "scout", width=320, height=240)
    result = detect_beacon(frame, estimate(frame, "scout"), np.eye(6)*1e-4)
    assert result["accepted"], result
    np.testing.assert_allclose([result["target"]["x"], result["target"]["y"]], [.27, -.19], atol=.025)


def test_actual_gl_context_owned_by_worker_snapshot_is_frozen():
    model, data = fixture_model()
    snapshot = capture_snapshot(model, data, epoch=3, host_unix_ns=12345, capture_id="frozen")
    data.mocap_pos[model.body_mocapid[model.body("fixture_0").id], :2] = [3., 3.]
    data.time = 99
    errors = []
    def worker():
        with SensorRenderer(model) as renderer:
            def wrong_thread():
                try:
                    renderer.render(snapshot, "scout")
                except RuntimeError as error:
                    errors.append(str(error))
            other = threading.Thread(target=wrong_thread)
            other.start(); other.join(timeout=3)
            return renderer.render(snapshot, "scout")
    with ThreadPoolExecutor(max_workers=1) as pool:
        frame = pool.submit(worker).result(timeout=15)
    assert errors and "GL owner thread" in errors[0]
    assert frame.stamp["simulation_ns"] == 12_345_000_000
    assert frame.stamp["host_unix_ns"] == 12345
    result = detect_beacon(frame, estimate(frame, "scout"), np.eye(6)*1e-4)
    assert result["accepted"], result
    assert abs(result["target"]["x"]) < .025


def test_calibrated_camera_lever_arm_covariance_and_input_validation():
    calibration = camera_calibration("inspector")
    covariance = np.diag([0., 0., 0., 0., 0., .1**2])
    shifted = camera_pose_covariance(covariance, np.eye(3), calibration)
    assert shifted[1, 1] == pytest.approx(.4**2*.1**2)
    with pytest.raises(ValueError):
        estimated_camera_pose([0, 0, 0], [1, 1, 0, 0], calibration)
    with pytest.raises(ValueError):
        camera_pose_covariance(-np.eye(6), np.eye(3), calibration)
