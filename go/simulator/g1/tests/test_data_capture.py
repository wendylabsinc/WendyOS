"""Real MuJoCo sensor capture, clock reset and spool integrity contracts."""
import base64
import hashlib
import io
import json
import threading

import numpy as np
from PIL import Image
import pytest

from g1_sim.data_capture import Capture, MAX_PACKET, RuntimeCapture, fixture_runtime


def rows(path):
    return [json.loads(line) for line in (path / "records.jsonl").read_bytes().splitlines()]


def test_coherent_camera_lidar_geometry_and_labels(tmp_path):
    rt = fixture_runtime()
    out = tmp_path / "capture"
    capture = Capture(out, max_frames=2)
    try:
        assert capture.sample(rt)
        rt.sim.data.time = .1
        rt.sim.data.mocap_pos[0, 0] = .5
        assert capture.sample(rt)
        assert not capture.sample(rt)  # Bounded without overwriting samples.
    finally:
        capture.close()
    records = rows(out)
    assert [r["kind"] for r in records] == ["geometry", "sample", "sample"]
    assert [r["simulation_ns"] for r in records[1:]] == [0, 100_000_000]
    before, after = [r["payload"] for r in records[1:]]
    assert before["map_sha256"] == after["map_sha256"]
    for payload, x in [(before, 0), (after, .5)]:
        assert payload["labels"]["world_from_body"]["position_m"] == [x, 0, 1]
        np.testing.assert_allclose(payload["calibration"]["body_from_lidar"]["position_m"], [.1, 0, .1])
        lidar = payload["lidar"]
        xyz = np.frombuffer(base64.b64decode(lidar["data_base64"]), dtype="<f4").reshape(-1, 3)
        assert len(xyz) == lidar["count"] == len(lidar["ray_indices"])
        assert np.isfinite(xyz).all()
        # Forward horizontal ray hits east wall at x=3.9, with sensor offset .1.
        point = xyz[lidar["ray_indices"].index(2 * 360 + 180)]
        assert point[0] == pytest.approx(3.9 - .1 - x, abs=1e-6)
        with Image.open(io.BytesIO(base64.b64decode(payload["camera"]["data_base64"]))) as image:
            assert image.size == (320, 180)
            assert np.asarray(image).std() > 5
        rotation = np.array(payload["labels"]["world_from_camera_optical"]["rotation_row_major"]).reshape(3, 3)
        np.testing.assert_allclose(rotation[:, 2], [1, 0, 0], atol=1e-12)
    manifest = json.loads((out / "manifest.json").read_text())
    raw = (out / "records.jsonl").read_bytes()
    assert manifest["complete"] and manifest["frames"] == 2
    assert manifest["bytes"] == len(raw)
    assert manifest["sha256"] == hashlib.sha256(raw).hexdigest()
    with pytest.raises(FileExistsError):
        Capture(out)


def test_pause_duplicate_epoch_and_geometry_changes(tmp_path):
    rt = fixture_runtime()
    capture = Capture(tmp_path / "capture")
    try:
        assert capture.sample(rt)
        assert not capture.sample(rt)
        rt.sim.mode = "paused"
        rt.sim.data.time = 1
        assert not capture.sample(rt)
        rt.sim.mode = "fixture"
        assert capture.sample(rt)
        rt.sim.epoch += 1
        rt.sim.data.time = 0
        assert capture.sample(rt)
        rt.sim.model.geom_pos[rt.sim.model.geom("box").id, 0] += 1
        rt.observation_generation += 1
        assert capture.sample(rt)
    finally:
        capture.close()
    records = rows(capture.path)
    samples = [r for r in records if r["kind"] == "sample"]
    assert [r["epoch"] for r in samples] == [0, 0, 1, 1]
    assert samples[1]["payload"]["clock_scope"] != samples[2]["payload"]["clock_scope"]
    assert samples[-1]["payload"]["map_sha256"] != samples[-2]["payload"]["map_sha256"]
    assert capture.skipped == 2


def test_budget_failure_is_explicit_and_never_complete(tmp_path):
    capture = Capture(tmp_path / "capture", max_bytes=MAX_PACKET)
    error = None
    try:
        capture.write("sample", {"large": "x" * MAX_PACKET}, 0, 0)
    except ValueError as exc:
        error = exc
    finally:
        capture.close(error)
    assert error
    manifest = json.loads((capture.path / "manifest.json").read_text())
    assert not manifest["complete"] and manifest["records"] == 0


def test_runtime_capture_worker_only_observes_and_finalizes(tmp_path):
    rt = fixture_runtime()
    rt.stop_event = threading.Event()
    before = rt.sim.data.mocap_pos.copy()
    worker = RuntimeCapture(rt, tmp_path / "capture", max_frames=1)
    thread = threading.Thread(target=worker.run)
    thread.start()
    thread.join(timeout=10)
    assert not thread.is_alive()
    assert worker.result["state"] == "finalized" and worker.result["frames"] == 1
    np.testing.assert_array_equal(rt.sim.data.mocap_pos, before)
    assert rt.sim.data.time == 0
