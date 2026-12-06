"""Map sampling and held-out capture contracts without room-specific fixtures."""

import json
from pathlib import Path
import sys
from types import SimpleNamespace

import numpy as np
import pytest

sys.path.insert(0, str(Path(__file__).resolve().parent))
import camera_external_dataset as dataset


class World:
    bounds = ((2., 3.2), (-2., -.8))

    def __init__(self, path=None, importer_path=None):
        self.provenance = {"model_sha256": "fixture", "limitations": ["test fixture"]}

    def valid_pose(self, xy):
        return all(lo <= v <= hi for v, (lo, hi) in zip(xy, self.bounds)) and not (xy[0] > 2.8 and xy[1] > -1.4)

    def geometry(self):
        return {"fixture": True}

    def capture(self, pose, simulation_ns=0):
        return {"ranges": np.full(360, 3., dtype=np.float32), "full_ranges": np.full(1800, 3., dtype=np.float32),
                "rgb": np.full((90, 160, 3), 100, dtype=np.uint8), "calibration": {"fixture": True},
                "host_clock": {"unix_ns": 987654321 + simulation_ns}, "world_sha256": "fixed-map"}

    def close(self):
        pass


def test_sampling_uses_imported_bounds_and_free_space():
    world = World()
    poses = dataset.sample_poses(world, 80, np.random.default_rng(42))
    assert poses.shape == (80, 3)
    assert all(world.valid_pose(p[:2]) for p in poses)
    assert np.all(np.abs(poses[:, 2]) <= np.pi)
    np.testing.assert_array_equal(poses, dataset.sample_poses(world, 80, np.random.default_rng(42)))
    grid = dataset.grid_positions(world)
    assert len(grid) and all(world.valid_pose(p) for p in grid)
    world.valid_pose = lambda xy: False
    with pytest.raises(ValueError, match="insufficient"):
        dataset.sample_poses(world, 1, np.random.default_rng(42))


def test_external_manifest_has_only_test_and_preserves_acquisition_time(tmp_path, monkeypatch):
    source = tmp_path/"room.wendysite"
    source.write_bytes(b"bounded test fixture")
    monkeypatch.setattr(dataset, "ImportedScene", World)
    out = tmp_path/"data"
    dataset.generate(SimpleNamespace(site=[str(source)], output=str(out), importer=None,
                                     poses_per_room=4, max_candidates=40000, seed=41))
    manifest = json.loads((out/"manifest.json").read_text())
    assert manifest["schema"] == "wendy.camera-external-dataset.v1" and manifest["complete"]
    assert set(manifest["splits"]) == {"test"}
    assert len(manifest["rooms"]) == 1
    assert set(manifest["sources"]) == {p.name for p in (out/"sources").iterdir()}
    for name, digest in manifest["sources"].items():
        assert dataset.sha(out/"sources"/name) == digest
    with np.load(out/"test.npz", allow_pickle=False) as data:
        assert data["features"].shape == (4, 32, 36)
        assert data["camera_features"].shape == (4, 32, 28)
        assert set(data["scenario"]) == {"baseline"}
        np.testing.assert_array_equal(data["simulation_ns"], np.arange(4)*100000000)
        np.testing.assert_array_equal(data["host_unix_ns"], 987654321+np.arange(4)*100000000)
        assert np.isfinite(data["features"]).all()
