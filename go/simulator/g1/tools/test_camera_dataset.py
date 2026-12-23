"""Paired-noise and spatial split contracts, with a tiny real-render integration."""

import json
from pathlib import Path
import sys
from types import SimpleNamespace

import numpy as np

sys.path.insert(0, str(Path(__file__).resolve().parent))
import camera_dataset as dataset
from camera_scorer import camera_descriptor
from scorer_scene import SceneWorld


def test_noise_and_dropout_are_paired_by_beam_even_when_validity_changes():
    original = {"ranges": np.full(360, 4., dtype=np.float32),
                "rgb": np.full((90, 160, 3), 100, dtype=np.uint8)}
    changed = {"ranges": original["ranges"].copy(), "rgb": original["rgb"].copy()}
    changed["ranges"][:47] = 0
    changed["ranges"][100:200] = 6
    changed["rgb"][0, 0] = 150
    baseline_ranges, baseline_image = dataset.augmentation(original, 713)
    changed_ranges, changed_image = dataset.augmentation(changed, 713)
    both_valid = (original["ranges"] > 0) & (changed["ranges"] > 0)
    np.testing.assert_array_equal(baseline_ranges[both_valid] == 0, changed_ranges[both_valid] == 0)
    retained = both_valid & (baseline_ranges > 0)
    np.testing.assert_allclose(baseline_ranges[retained]-original["ranges"][retained],
                               changed_ranges[retained]-changed["ranges"][retained], atol=5e-7)
    np.testing.assert_array_equal(baseline_image[1:], changed_image[1:])
    assert np.all(changed_ranges[:47] == 0)


def test_placement_retains_tile_guard_and_rejects_obstacle_footprints():
    with SceneWorld("room_a") as world:
        tiles = dataset.all_tiles(world)
        rng = np.random.default_rng(42)
        for i in range(len(tiles)*2):
            pose, tile = dataset.placement(rng, tiles, i, world)
            local = pose[:2] - (np.array(tile)-3)
            assert world.valid_pose(pose[:2])
            assert np.all(local >= .15-1e-6) and np.all(local <= .85+1e-6)
            assert tuple(np.floor(pose[:2]+3).astype(int)) == tuple(tile)


def test_tiny_dataset_keeps_room_b_out_of_fit_splits_and_pairs_scenarios(tmp_path, monkeypatch):
    def small_bank(world, output, room):
        rng = np.random.default_rng(19)
        tiles = dataset.all_tiles(world)
        poses, ranges, descriptors = [], [], []
        for i in range(32):
            pose, _ = dataset.placement(rng, tiles, i, world)
            capture = world.capture(pose)
            poses.append(pose)
            ranges.append(capture["ranges"])
            descriptors.append(camera_descriptor(capture["rgb"]))
        bank = dict(poses=np.array(poses), ranges=np.array(ranges), descriptors=np.array(descriptors))
        np.savez_compressed(output/f"{room}-bank.npz", **bank)
        dataset.save_json(output/f"{room}-geometry.json", world.geometry())
        return bank

    proposed = []
    original_propose = dataset.propose

    def observed_only_propose(observed, bank, count):
        # Candidate search accepts only measured ranges and the fixed map bank.
        assert observed.shape == (360,) and bank.ndim == 2 and bank.shape[1] == 360
        result = original_propose(observed, bank, count)
        proposed.append(result.copy())
        return result

    monkeypatch.setattr(dataset, "create_bank", small_bank)
    monkeypatch.setattr(dataset, "propose", observed_only_propose)
    root = tmp_path / "dataset"
    dataset.generate(SimpleNamespace(output=str(root), seed=20261207,
                                     train_samples=4, eval_samples=4, test_poses=4))
    manifest = json.loads((root/"manifest.json").read_text())
    groups = {name: set(map(tuple, entry["tiles"])) for name, entry in manifest["splits"].items()}
    for a in groups:
        for b in groups:
            if a != b:
                assert groups[a].isdisjoint(groups[b])
    for split in ("train", "validation", "calibration"):
        with np.load(root/f"{split}.npz", allow_pickle=False) as data:
            assert set(data["room"]) == {"room_a"}
            assert set(data["scenario"]) == {"baseline"}
    with np.load(root/"test.npz", allow_pickle=False) as data:
        assert set(data["room"]) == {"room_a", "room_b"}
        assert len(data["truth"]) == 4*2*len(dataset.SCENARIOS)
        for room in ("room_a", "room_b"):
            for base_id in range(4):
                selected = (data["room"] == room) & (data["base_pose_id"] == base_id)
                assert set(data["scenario"][selected]) == set(dataset.SCENARIOS)
                truth = data["truth"][selected]
                np.testing.assert_array_equal(truth, np.repeat(truth[:1], len(truth), axis=0))
        np.testing.assert_array_equal(data["simulation_ns"], np.arange(len(data["truth"]))*100_000_000)
        assert np.isfinite(data["features"]).all() and np.isfinite(data["camera_features"]).all()
    assert len(proposed) == 4*3+4*2*len(dataset.SCENARIOS)
