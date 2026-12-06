import json
from types import SimpleNamespace

import numpy as np
import pytest
import torch

from tools import camera_scorer as scorer
from tools.camera_external_eval import DATASET_SCHEMA, evaluate
from tools.test_camera_scorer import make_dataset


def _write_json(path, value):
    path.write_text(json.dumps(value))


@pytest.fixture
def external_run(tmp_path):
    original = tmp_path / "original"
    make_dataset(original)
    manifest = json.loads((original / "manifest.json").read_text())
    manifest["rooms"] = {}
    for i, room in enumerate(("room_a", "room_b")):
        path = original / f"{room}.json"
        _write_json(path, {"frame": "simulation_world", "size_m": [i + 2, 4, 3]})
        manifest["rooms"][room] = {"geometry_file": path.name, "geometry_sha256": scorer.sha(path)}
    _write_json(original / "manifest.json", manifest)
    model_root = tmp_path / "model"
    model_root.mkdir()
    training = {}
    for variant, dimension in (("lidar", 36), ("fusion", 64)):
        folder = model_root / variant
        folder.mkdir()
        torch.manual_seed(7)
        model = scorer.make_model(dimension)
        torch.save(model.state_dict(), folder / "weights.pt")
        np.savez(folder / "normalization.npz", mean=np.zeros(dimension, np.float32), std=np.ones(dimension, np.float32))
        info = {"schema": scorer.VERSION, "variant": variant, "dimension": dimension,
                "dataset_manifest_sha256": scorer.sha(original / "manifest.json"),
                "weights_sha256": scorer.sha(folder / "weights.pt"),
                "normalization_sha256": scorer.sha(folder / "normalization.npz"),
                "source_sha256": scorer.sha(scorer.__file__), "training_rooms": ["room_a"],
                "parameters": sum(p.numel() for p in model.parameters()),
                "calibration": {"scale": 1., "bias": 0.}}
        _write_json(folder / "model.json", info)
        training[variant] = info
    # Deliberately freeze a baseline that fails on the external fixture. The
    # evaluator must not switch to the externally perfect baseline at index 0.
    training["geometry"] = {"index": 1, "name": "trimmed_l1_80pct", "validation_success": [.8, .9, .7],
                            "calibration": {"scale": 1., "bias": 0.}}
    _write_json(model_root / "training.json", training)
    external = tmp_path / "external"
    external.mkdir()
    data, _ = scorer.load_split(original, "test")
    data["room"] = np.full(len(data["truth"]), "room_c")
    data["grid_has_match"] = np.ones(len(data["truth"]), dtype=bool)
    data["baselines"][:, :, 1] = np.arange(data["labels"].shape[1])
    np.savez_compressed(external / "test.npz", **data)
    _write_json(external / "room_c.json", {"frame": "simulation_world", "size_m": [7, 5, 3]})
    _write_json(external / "manifest.json", {"schema": DATASET_SCHEMA, "complete": True,
        "splits": {"test": {"file": "test.npz", "sha256": scorer.sha(external / "test.npz")}},
        "distinct_physical_rooms_declared": True,
        "rooms": {"room_c": {"source_name": "Attic Color.wendysite", "geometry_file": "room_c.json", "geometry_sha256": scorer.sha(external / "room_c.json")}}})
    return SimpleNamespace(training_dataset=original, dataset=external, model=model_root, output=tmp_path / "report.json")


def test_frozen_external_evaluation_preserves_selection_and_provenance(external_run, monkeypatch):
    args = external_run
    before = {variant: scorer.sha(args.model / variant / "weights.pt") for variant in ("lidar", "fusion")}

    def forbidden(*args, **kwargs):
        raise AssertionError("external evaluation must not fit or select models")

    monkeypatch.setattr(scorer, "train", forbidden)
    monkeypatch.setattr(scorer, "_fit_calibration", forbidden)
    report = evaluate(args)
    assert report["geometry_baseline"]["index"] == 1
    assert report["models"]["geometry"]["overall"]["success_rate"] == 0.
    assert report["proposal_recall_by_room"] == {"room_c": 1.}
    assert report["grid_coverage_by_room"] == {"room_c": 1.}
    assert report["rooms"]["room_c"]["source_name"] == "Attic Color.wendysite"
    assert report["rooms"]["room_c"]["shortlist_recall_given_grid_match"] == 1.
    assert report["models"]["fusion"]["by_room"]["room_c"]["samples"] == 20
    assert report["paired"]["overall"]["samples"] == 20
    assert report["provenance"]["external_dataset_manifest_sha256"] == scorer.sha(args.dataset / "manifest.json")
    assert args.output.with_suffix(".external-manifest.json").read_bytes() == (args.dataset / "manifest.json").read_bytes()
    with np.load(args.output.with_suffix(".predictions.npz"), allow_pickle=False) as predictions:
        assert predictions["fusion_logits"].shape == (20, 4)
        assert (predictions["geometry_candidate_index"] == 3).all()
        assert predictions["base_pose_id"].tolist() == list(range(20))
    for variant, digest in before.items():
        assert scorer.sha(args.model / variant / "weights.pt") == digest
    with pytest.raises(FileExistsError):
        evaluate(args)


@pytest.mark.parametrize("duplicate", ["id", "bytes", "canonical"])
def test_rejects_previously_seen_rooms_and_geometries(external_run, duplicate):
    args = external_run
    path = args.dataset / "manifest.json"
    manifest = json.loads(path.read_text())
    if duplicate == "id":
        manifest["rooms"]["room_b"] = manifest["rooms"].pop("room_c")
    else:
        old = args.training_dataset / "room_b.json"
        new = args.dataset / "room_c.json"
        new.write_bytes(old.read_bytes() if duplicate == "bytes" else json.dumps(json.loads(old.read_bytes()), indent=4).encode())
        manifest["rooms"]["room_c"]["geometry_sha256"] = scorer.sha(new)
    _write_json(path, manifest)
    with pytest.raises(ValueError, match="overlap|duplicates"):
        evaluate(args)
    assert not args.output.exists()


def test_rejects_changed_original_manifest(external_run):
    args = external_run
    path = args.training_dataset / "manifest.json"
    path.write_text(path.read_text() + "\n")
    with pytest.raises(ValueError, match="training manifest"):
        evaluate(args)


def test_rejects_external_training_splits_and_corrupt_test(external_run):
    args = external_run
    path = args.dataset / "manifest.json"
    manifest = json.loads(path.read_text())
    manifest["splits"]["validation"] = manifest["splits"]["test"]
    _write_json(path, manifest)
    with pytest.raises(ValueError, match="only an external test split"):
        evaluate(args)
    del manifest["splits"]["validation"]
    _write_json(path, manifest)
    with (args.dataset / "test.npz").open("ab") as stream:
        stream.write(b"corrupt")
    with pytest.raises(ValueError, match="checksum"):
        evaluate(args)
