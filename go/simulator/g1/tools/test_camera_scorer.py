import json
from types import SimpleNamespace

import numpy as np
import pytest

from tools.camera_scorer import (CAMERA_FEATURE_NAMES, DESCRIPTOR_SIZE, _pose_success,
    camera_descriptor, camera_features, evaluate, inputs, load_model, load_split,
    paired_comparison, require_disjoint, score, sha, train)


def test_image_matching_preserves_spatial_structure_and_candidate_order():
    image = np.zeros((90, 160, 3), dtype=np.uint8)
    image[:, :80] = [190, 80, 20]
    image[30:60, 110:130] = [10, 200, 80]
    descriptor = camera_descriptor(image)
    assert descriptor.shape == (DESCRIPTOR_SIZE,)
    reversed_ = camera_descriptor(image[:, ::-1])
    expected = np.stack([descriptor, reversed_])
    features = camera_features(descriptor, expected)
    assert features.shape == (2, len(CAMERA_FEATURE_NAMES)) == (2, 28)
    assert np.isfinite(features).all()
    assert features[0, 0] == 0 and features[1, 0] > .1
    np.testing.assert_array_equal(features, camera_features(descriptor, expected[::-1])[::-1])
    blank = camera_descriptor(np.zeros_like(image))
    assert np.isfinite(camera_features(blank, np.stack([blank, descriptor]))).all()


def test_descriptor_rejects_bad_pixels_and_inputs_ignore_labels():
    with pytest.raises(ValueError):
        camera_descriptor(np.zeros((90, 160, 3), dtype=np.float32))
    with pytest.raises(ValueError):
        camera_features(np.zeros(3), np.zeros((4, 3)))
    data = {"features": np.zeros((2, 3, 36)), "camera_features": np.ones((2, 3, 28)),
            "truth": np.zeros((2, 3)), "room": np.array(["a", "a"])}
    before = inputs(data, "fusion")
    data["truth"][:] = 99
    data["room"][:] = "b"
    np.testing.assert_array_equal(inputs(data, "fusion"), before)


def test_spatial_leakage_and_heading_boundaries():
    a = {"room": np.array(["a"]), "tile": np.array([[1, 2]])}
    with pytest.raises(ValueError, match="overlap"):
        require_disjoint({"train": a, "test": a})
    b = {"room": np.array(["b"]), "tile": np.array([[1, 2]])}
    require_disjoint({"train": a, "test": b})
    truth = np.array([[0, 0, np.pi-.01]])
    candidates = np.array([[[0, 0, -np.pi+.01], [.31, 0, np.pi-.01]]])
    assert _pose_success(candidates, truth).tolist() == [[True, False]]


def make_dataset(path):
    path.mkdir()
    rng = np.random.default_rng(42)
    manifest = {"schema": "test-fusion-dataset", "complete": True, "splits": {}}
    for split_id, split in enumerate(("train", "validation", "calibration", "test")):
        n, k = 20, 4
        truth = np.zeros((n, 3), dtype=np.float32)
        poses = np.zeros((n, k, 3), dtype=np.float32)
        poses[:, :, 0] = np.arange(k)
        features = rng.normal(0, .05, (n, k, 36)).astype(np.float32)
        features[:, :, 0] += np.arange(k)
        camera = rng.normal(0, .02, (n, k, 28)).astype(np.float32)
        camera[:, :, 0] += np.arange(k)
        labels = _pose_success(poses, truth)
        baselines = np.tile(-np.arange(k)[None, :, None], (n, 1, 3)).astype(np.float32)
        filename = split + ".npz"
        np.savez_compressed(path/filename, features=features, camera_features=camera,
                            labels=labels, candidate_poses=poses, truth=truth, baselines=baselines,
                            room=np.full(n, "room_b" if split == "test" else "room_a"),
                            scenario=np.full(n, "baseline"), tile=np.tile([split_id, 0], (n, 1)),
                            base_pose_id=np.arange(n))
        manifest["splits"][split] = {"file": filename, "sha256": sha(path/filename)}
    (path/"manifest.json").write_text(json.dumps(manifest))


@pytest.mark.parametrize("hidden", [(64, 32), (128, 64, 32)])
def test_train_calibrate_evaluate_and_tamper_checks(tmp_path, hidden):
    dataset = tmp_path/"dataset"
    make_dataset(dataset)
    model = tmp_path/"model"
    train(SimpleNamespace(dataset=dataset, output=model, epochs=3, seed=7, hidden=hidden))
    data, _ = load_split(dataset, "test")
    for variant, dimension in (("lidar", 36), ("fusion", 64)):
        loaded = load_model(model/variant)
        assert loaded[1]["dimension"] == dimension
        assert loaded[1]["hidden"] == list(hidden)
        logits, probability = score(loaded, data)
        assert logits.shape == (20, 4) and probability.shape == (20,)
        assert np.isfinite(logits).all() and ((0 <= probability) & (probability <= 1)).all()
    output = tmp_path/"report.json"
    evaluate(SimpleNamespace(dataset=dataset, model=model, split="test", output=output))
    report = json.loads(output.read_text())
    assert report["models"]["fusion"]["unseen_rooms"]["samples"] == 20
    assert report["paired"]["overall"]["samples"] == 20
    assert report["geometry_baseline"]["index"] == 0
    with (dataset/"test.npz").open("ab") as f:
        f.write(b"corrupt")
    with pytest.raises(ValueError, match="checksum"):
        load_split(dataset, "test")
