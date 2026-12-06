"""Image-only retrieval, pose-label isolation and frozen training round trip."""

import json
from pathlib import Path
import sys
from types import SimpleNamespace

import numpy as np
import pytest

sys.path.insert(0, str(Path(__file__).resolve().parent))
import camera_only_scorer as scorer


def bank_fixture():
    rng = np.random.default_rng(42)
    images = rng.integers(0, 256, (48, 16, 16, 3), dtype=np.uint8)
    return images, {"descriptors": np.stack([scorer.camera_descriptor(image) for image in images]),
                    "poses": np.column_stack((np.arange(48), np.zeros((48, 2)))).astype(np.float32)}


def test_retrieval_searches_whole_bank_and_rejects_bad_inputs():
    images, bank = bank_fixture()
    indices, values = scorer.image_candidates(images[42], bank)
    assert indices[0] == 42 and len(indices) == 32
    assert values.shape == (32, 28)
    with pytest.raises(ValueError):
        scorer.propose_camera(np.full(320, np.nan), bank["descriptors"])
    with pytest.raises(ValueError):
        scorer.propose_camera(bank["descriptors"][0], bank["descriptors"], 49)


def test_query_pose_and_lidar_never_enter_camera_features_or_proposals():
    images, bank = bank_fixture()
    captures = {"images": images[:2], "room": np.array(["a", "a"]), "truth": bank["poses"][:2].copy(),
                "tile": np.zeros((2, 2)), "scenario": np.array(["baseline"]*2), "base_pose_id": np.arange(2),
                "observed": np.full((2, 360), np.nan)}
    before = scorer.examples(captures, {"a": bank})
    captures["truth"][:] = 1000
    captures["observed"][:] = -999
    after = scorer.examples(captures, {"a": bank})
    np.testing.assert_array_equal(before["features"], after["features"])
    np.testing.assert_array_equal(before["candidates"], after["candidates"])
    assert before["labels"].any() and not after["labels"].any()


def camera_dataset(root):
    root.mkdir()
    images, bank = bank_fixture()
    np.savez(root/"bank.npz", **bank)
    manifest = {"schema": "wendy.camera-scorer-dataset.v1", "complete": True,
                "rooms": {"a": {"bank_file": "bank.npz", "bank_sha256": scorer.sha(root/"bank.npz")}},
                "splits": {}}
    for index, split in enumerate(("train", "validation", "calibration", "test")):
        selected = np.arange(index*8, index*8+8)
        # No LiDAR arrays exist in this archive or its reference bank.
        np.savez(root/f"{split}.npz", images=images[selected], truth=bank["poses"][selected],
                 room=np.full(8, "a"), tile=np.tile([index, 0], (8, 1)),
                 scenario=np.full(8, "baseline"), base_pose_id=selected)
        manifest["splits"][split] = {"file": f"{split}.npz", "sha256": scorer.sha(root/f"{split}.npz")}
    (root/"manifest.json").write_text(json.dumps(manifest))


@pytest.mark.parametrize("hidden", [(64, 32), (128, 64, 32)])
def test_training_evaluation_and_inference_need_no_lidar(tmp_path, hidden):
    dataset, model = tmp_path/"dataset", tmp_path/"model"
    camera_dataset(dataset)
    scorer.train(SimpleNamespace(dataset=dataset, output=model, epochs=3, seed=7, hidden=hidden))
    loaded = scorer.load_model(model)
    assert loaded[1]["dimension"] == 28 and loaded[1]["hidden"] == list(hidden)
    state = scorer.torch.load(model/"last.pt", map_location="cpu", weights_only=True)
    assert state["epoch"] == 3 and state["optimizer"]["state"]
    assert state["numpy_rng"] and len(state["torch_rng"])
    report_path = tmp_path/"report.json"
    scorer.evaluate(SimpleNamespace(dataset=dataset, model=model, output=report_path))
    report = json.loads(report_path.read_text())
    assert report["overall"]["samples"] == 8
    assert report["proposal_recall"] == 1.
    assert report["timing"]["samples"] == 8
    assert report["timing"]["maximum_confidence_difference"] < 1e-5
    with (model/"weights.pt").open("ab") as target:
        target.write(b"tamper")
    with pytest.raises(ValueError, match="checksum"):
        scorer.load_model(model)


def test_training_rejects_split_leakage(tmp_path):
    dataset = tmp_path/"dataset"
    camera_dataset(dataset)
    manifest = json.loads((dataset/"manifest.json").read_text())
    manifest["splits"]["validation"] = manifest["splits"]["train"]
    (dataset/"manifest.json").write_text(json.dumps(manifest))
    with pytest.raises(ValueError, match="overlap"):
        scorer.train(SimpleNamespace(dataset=dataset, output=tmp_path/"bad-model", epochs=1, seed=7))
