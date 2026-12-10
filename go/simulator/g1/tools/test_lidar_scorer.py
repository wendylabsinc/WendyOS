import math

import numpy as np
import pytest

from tools.lidar_scorer import (BEAMS, World, corrupt, errors, features, geometric_scores,
                               make_model, matches, propose, split_tiles)


def test_spatial_groups_are_disjoint_and_repeatable():
    groups = split_tiles(42)
    assert groups == split_tiles(42)
    sets = {key: set(map(tuple, values)) for key, values in groups.items()}
    for a in sets:
        for b in sets:
            if a != b:
                assert sets[a].isdisjoint(sets[b])
    assert all(len(group) >= 4 for group in sets.values())


def test_real_raycast_recovers_exact_candidate_without_pose_input():
    world = World()
    poses = np.array([[-1., .3, .7], [2., -1., -.2], [0., 2., 1.2]])
    bank = np.stack([world.scan(pose) for pose in poses])
    for i, observed in enumerate(bank):
        indices = propose(observed, bank, k=3)
        assert indices[0] == i
        values, names = features(observed, bank)
        assert values.shape == (3, 36) and len(names) == 36
        assert np.isfinite(values).all()
        assert geometric_scores(observed, bank)[:, 0].argmax() == i
        # Candidate order can change without altering each candidate's features.
        shuffled, _ = features(observed, bank[::-1])
        np.testing.assert_array_equal(values, shuffled[::-1])


def test_heading_wrap_and_joint_success_thresholds():
    truth = np.array([0., 0., math.pi-.01])
    poses = np.array([[.1, 0., -math.pi+.01], [.31, 0., math.pi-.01], [0., 0., math.pi-.3]])
    assert matches(poses, truth).tolist() == [True, False, False]
    assert errors(poses, truth)[1][0] == pytest.approx(.02)


def test_missing_returns_never_invent_free_space():
    empty = np.zeros(len(BEAMS), dtype=np.float32)
    with pytest.raises(ValueError, match="insufficient"):
        propose(empty, np.ones((3, len(BEAMS))))
    with pytest.raises(ValueError, match="insufficient"):
        features(empty, np.ones((3, len(BEAMS))))
    clean = np.full(len(BEAMS), 3., dtype=np.float32)
    clean[:30] = 0
    noisy = corrupt(clean, np.random.default_rng(42), "foreground")
    assert np.all(noisy[:30] == 0)
    assert np.isfinite(noisy).all() and (noisy >= 0).all()
    np.testing.assert_array_equal(noisy, corrupt(clean, np.random.default_rng(42), "foreground"))


def test_model_is_small_and_scores_candidates_independently():
    import torch
    torch.manual_seed(7)
    model = make_model(36)
    assert sum(p.numel() for p in model.parameters()) == 4481
    x = torch.randn(4, 36)
    with torch.inference_mode():
        np.testing.assert_allclose(model(x).numpy(), torch.cat([model(row[None]) for row in x]).numpy(), atol=1e-7)
