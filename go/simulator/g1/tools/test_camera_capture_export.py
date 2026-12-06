import base64
import hashlib
import io
import json
from pathlib import Path

import numpy as np
from PIL import Image
import pytest

from tools import camera_capture_export as exporter
from tools.camera_capture_export import BEAMS, export_capture, sha
from tools.scorer_scene import SceneWorld


def dataset_fixture(root):
    root.mkdir()
    images = np.random.default_rng(42).integers(0, 256, (2, 90, 160, 3), dtype=np.uint8)
    measured = np.full((2, len(BEAMS)), 2., dtype=np.float32)
    measured[0, :30] = 0
    rooms = np.array(["room_a", "room_b"])
    np.savez_compressed(root/"train.npz", observed=measured, images=images,
                        truth=np.array([[0., -1., .4], [.5, -2., -.5]], dtype=np.float32),
                        room=rooms, scenario=np.array(["baseline", "desk_15cm"]),
                        simulation_ns=np.array([0, 100000000], dtype=np.int64),
                        host_unix_ns=np.array([123456789, 234567890], dtype=np.int64),
                        world_sha256=np.array(["a"*64, "b"*64]))
    room_manifest = {}
    for room in rooms:
        with SceneWorld(str(room)) as world:
            geometry = world.geometry()
        filename = f"{room}-geometry.json"
        (root/filename).write_text(json.dumps(geometry))
        room_manifest[str(room)] = {"geometry_file": filename, "geometry_sha256": sha(root/filename)}
    source = Path(__file__).with_name("scorer_scene.py")
    manifest = {"schema": "wendy.camera-scorer-dataset.v1", "complete": True,
                "sources": {"scorer_scene.py": sha(source)}, "rooms": room_manifest,
                "splits": {"train": {"file": "train.npz", "sha256": sha(root/"train.npz")}},
                "training_conditions": "test fixture"}
    (root/"manifest.json").write_text(json.dumps(manifest))
    return images, measured


def test_lossless_images_measured_points_and_original_timestamps(tmp_path):
    source = tmp_path/"dataset"
    images, measured = dataset_fixture(source)
    output = tmp_path/"export"
    result = export_capture(source, "train", output)
    assert result["complete"] and result["frames"] == 2 and result["records"] == 4
    raw = (output/"records.jsonl").read_bytes()
    assert hashlib.sha256(raw).hexdigest() == result["sha256"]
    records = [json.loads(line) for line in raw.splitlines()]
    geometry = [r for r in records if r["kind"] == "geometry"]
    samples = [r for r in records if r["kind"] == "sample"]
    assert len(geometry) == 2
    for index, row in enumerate(samples):
        payload = row["payload"]
        decoded = Image.open(io.BytesIO(base64.b64decode(payload["camera"]["data_base64"])))
        np.testing.assert_array_equal(np.asarray(decoded), images[index])
        lidar = payload["lidar"]
        xyz = np.frombuffer(base64.b64decode(lidar["data_base64"]), dtype="<f4").reshape(-1, 3)
        valid = measured[index] > 0
        np.testing.assert_array_equal(lidar["ray_indices"], BEAMS[valid])
        np.testing.assert_allclose(np.linalg.norm(xyz, axis=1), measured[index, valid], atol=1e-6)
        assert row["simulation_ns"] == index*100000000
        assert payload["acquisition_host"]["unix_ns"] == (123456789, 234567890)[index]
        assert payload["labels"]["world_from_body"]["position_m"][2] == 1.
        np.testing.assert_allclose(payload["calibration"]["body_from_lidar"]["position_m"], [.1, 0, .1])
        assert payload["source_dataset_sha256"] == sha(source/"manifest.json")
        assert payload["source_sample_index"] == index


def test_corrupt_dataset_fails_before_creating_output(tmp_path):
    source = tmp_path/"dataset"
    dataset_fixture(source)
    with (source/"train.npz").open("ab") as f:
        f.write(b"changed")
    with pytest.raises(ValueError, match="checksum"):
        export_capture(source, "train", tmp_path/"export")
    assert not (tmp_path/"export").exists()


def external_fixture(root):
    images, measured = dataset_fixture(root)
    with np.load(root / "train.npz", allow_pickle=False) as archive:
        data = {key: archive[key] for key in archive.files}
    data["room"] = np.full(2, "unseen_scan")
    np.savez_compressed(root / "test.npz", **data)
    calibration = {"camera": {"width": 160, "height": 90, "frame": "camera_optical_frame",
                    "intrinsics_fx_fy_cx_cy": [78., 78., 80., 45.], "distortion": [0.] * 5},
        "body_from_lidar": {"position_m": [.1, 0., .1], "rotation_row_major": np.eye(3).reshape(-1).tolist()},
        "body_from_camera_optical": {"position_m": [.15, 0., .2], "rotation_row_major": [0., 0., 1., -1., 0., 0., 0., -1., 0.]}}
    manifest = json.loads((root / "manifest.json").read_text())
    manifest["schema"] = "wendy.camera-external-dataset.v1"
    room = manifest["rooms"]["room_a"]
    room.update(calibration=calibration, source_name="Attic Color.wendysite", source_sha256="c" * 64,
                provenance={"physical_room_identity_verified": True})
    manifest["rooms"] = {"unseen_scan": room}
    manifest["splits"] = {"test": {"file": "test.npz", "sha256": sha(root / "test.npz")}}
    (root / "sources").mkdir()
    for name in ("camera_external_dataset.py", "imported_scene.py", "camera_dataset.py", "scorer_scene.py", "camera_scorer.py", "lidar_scorer.py"):
        path = Path(__file__).with_name(name)
        (root / "sources" / name).write_bytes(path.read_bytes())
        manifest["sources"][name] = sha(path)
    (root / "manifest.json").write_text(json.dumps(manifest))
    return images, measured, calibration


def test_external_export_uses_frozen_calibration_without_scene_lookup(tmp_path, monkeypatch):
    source = tmp_path / "dataset"
    images, _, calibration = external_fixture(source)

    def forbidden(*args, **kwargs):
        raise AssertionError("external export must not construct SceneWorld")

    monkeypatch.setattr(exporter, "_calibration", forbidden)
    monkeypatch.setattr(exporter, "SceneWorld", forbidden)
    output = tmp_path / "export"
    result = export_capture(source, "test", output)
    assert result["complete"] and result["frames"] == 2
    records = [json.loads(row) for row in (output / "records.jsonl").read_text().splitlines()]
    geometry = records[0]["payload"]
    assert geometry["source_name"] == "Attic Color.wendysite"
    assert geometry["provenance"]["physical_room_identity_verified"]
    for i, record in enumerate(records[1:]):
        payload = record["payload"]
        assert payload["calibration"] == calibration
        assert payload["source_calibration_sha256"] == geometry["calibration_sha256"]
        pixels = np.asarray(Image.open(io.BytesIO(base64.b64decode(payload["camera"]["data_base64"]))))
        np.testing.assert_array_equal(pixels, images[i])
        assert record["simulation_ns"] == i * 100000000


@pytest.mark.parametrize("corruption", ["intrinsics", "dimensions", "rotation", "position", "source"])
def test_external_calibration_and_source_corruption_fail_before_output(tmp_path, corruption):
    source = tmp_path / "dataset"
    external_fixture(source)
    path = source / "manifest.json"
    manifest = json.loads(path.read_text())
    calibration = manifest["rooms"]["unseen_scan"]["calibration"]
    if corruption == "intrinsics":
        calibration["camera"]["intrinsics_fx_fy_cx_cy"][0] = float("nan")
    elif corruption == "dimensions":
        calibration["camera"]["width"] = 320
    elif corruption == "rotation":
        calibration["body_from_camera_optical"]["rotation_row_major"] = [0.] * 9
    elif corruption == "position":
        calibration["body_from_lidar"]["position_m"] = [0., 1.]
    else:
        manifest["sources"]["imported_scene.py"] = "0" * 64
    path.write_text(json.dumps(manifest))
    with pytest.raises(ValueError, match="calibration|capture source differs"):
        export_capture(source, "test", tmp_path / "export")
    assert not (tmp_path / "export").exists()
