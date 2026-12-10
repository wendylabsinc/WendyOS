"""Measured-cloud fixtures for the passive simulator localization prototype."""

import math

import numpy as np
import pytest

from g1_sim.map_localization import PoseTracker, _anchor_overlap, _apply, _compose, _inverse, _sample


def structure(*, symmetric=False, scale=1.):
    segments = [((-3, -2), (3, -2)), ((3, -2), (3, 2)),
                ((3, 2), (-3, 2)), ((-3, 2), (-3, -2))]
    if not symmetric:
        segments += [((1., -.2), (1., 1.3)), ((-1., 1.5), (-.4, .4))]
    result = []
    for start, end in segments:
        for xy in np.linspace(start, end, int(np.linalg.norm(np.subtract(start, end))/.07)+1):
            for z in (1.5, 1.9, 2.3):
                result.append([xy[0]*scale, xy[1]*scale, z])
    return np.asarray(result)


def observe(points, pose):
    return np.column_stack((_apply(points[:, :2], _inverse(pose)), points[:, 2]-1.))


def test_unknown_map_and_bounded_odometry_drift_correction():
    wall = structure()
    tracker = PoseTracker()
    anchor = np.array([20., -5., .3])
    first = tracker.update(observe(wall, [0, 0, 0]), anchor, "epoch-a")
    assert first["state"] == "unknown" and first["local_trusted"]
    np.testing.assert_array_equal(first["local_pose"], [0, 0, 0])
    truth = np.array([.5, .1, .04])
    odometry = _compose(anchor, [.65, .04, .08])
    result = tracker.update(observe(wall, truth), odometry, "epoch-a")
    assert result["local_trusted"], result
    assert np.linalg.norm(np.array(result["local_pose"][:2])-truth[:2]) < .10
    assert abs(result["local_pose"][2]-truth[2]) < .035
    assert len(tracker.export_structure()) <= 2048
    assert (tracker.export_structure()[:, 2] > 1.3).all()
    exported = tracker.export_structure()
    exported[:] = 0
    assert tracker.export_structure().any()


def test_learn_unknown_room_then_recognize_shifted_odometry_on_independent_views():
    wall = structure()
    learned = PoseTracker()
    learned.update(observe(wall, [0, 0, 0]), [0, 0, 0], 1)
    learned.update(observe(wall, [.5, .1, .05]), [.5, .1, .05], 1)
    saved = {"learned-room": {"structure": learned.export_structure(),
                             "localization_structure": learned.export_structure()}}
    tracker = PoseTracker()
    truth = np.array([.7, -.5, .4])
    shifted_origin = np.array([50., 10., 1.7])
    points = observe(wall, truth)
    first = tracker.update(points, shifted_origin, 9, saved)
    assert first["room_id"] is None and not first["room_trusted"], first
    duplicate = tracker.update(points, shifted_origin, 9, saved)
    assert duplicate["room_id"] is None, duplicate
    next_truth = np.array([1.1, -.45, .42])
    next_odom = _compose(shifted_origin, _compose(_inverse(truth), next_truth))
    result = tracker.update(observe(wall, next_truth), next_odom, 9, saved)
    assert result["state"] == "recognized" and result["room_id"] == "learned-room", result
    estimated = _compose(result["room_from_local"], result["local_pose"])
    assert np.linalg.norm(estimated[:2]-next_truth[:2]) < .12
    assert abs(estimated[2]-next_truth[2]) < .04
    # Growing map contents cannot rewrite the frozen registration anchor or
    # invalidate an already confirmed identity in that anchor's coordinate frame.
    saved["learned-room"]["structure"] = structure(scale=3.)
    result = tracker.update(observe(wall, next_truth), next_odom, 9, saved)
    assert result["room_trusted"] and result["room_id"] == "learned-room"


def test_ambiguous_room_ids_and_symmetric_poses_abstain():
    wall = structure()
    saved = {"first": {"structure": wall}, "second": {"structure": wall.copy()}}
    result = PoseTracker().update(observe(wall, [.4, .2, .3]), [0, 0, 0], 0, saved)
    assert result["state"] == "ambiguous" and result["room_id"] is None
    rectangle = structure(symmetric=True)
    result = PoseTracker().update(observe(rectangle, [.4, .2, .3]), [0, 0, 0], 0,
                                  {"rectangle": {"structure": rectangle}})
    assert result["state"] == "ambiguous" and result["room_id"] is None


def test_unknown_geometry_is_not_forced_into_saved_room():
    wall = structure()
    result = PoseTracker().update(observe(wall, [0, 0, 0]), [0, 0, 0], 0,
                                  {"different": {"structure": structure(scale=2.)}})
    assert result["room_id"] is None and result["state"] in ("unknown", "ambiguous")


def test_epoch_and_explicit_reset_start_fresh_local_maps():
    tracker = PoseTracker()
    wall = structure()
    tracker.update(observe(wall, [0, 0, 0]), [100, 20, .5], "old")
    different = structure(scale=2.)
    result = tracker.update(observe(different, [1, 0, .4]), [-40, 0, -.2], "new")
    np.testing.assert_array_equal(result["local_pose"], [0, 0, 0])
    assert result["room_id"] is None
    expected = observe(different, [1, 0, .4])
    assert tracker.export_structure()[:, 0].max() == pytest.approx(expected[:, 0].max(), abs=.15)
    tracker.reset()
    result = tracker.update(observe(wall, [.5, 0, .2]), [99, 99, 1], "new")
    np.testing.assert_array_equal(result["local_pose"], [0, 0, 0])


def test_low_furniture_does_not_change_structural_alignment():
    wall = structure()
    rng = np.random.default_rng(42)
    furniture = rng.uniform([-2, -2, -.8], [2, 2, .2], (1000, 3))
    points = observe(wall, [0, 0, 0])
    plain, cluttered = PoseTracker(), PoseTracker()
    a = plain.update(points, [0, 0, 0], 0)
    b = cluttered.update(np.concatenate((points, furniture)), [0, 0, 0], 0)
    assert a == b
    np.testing.assert_array_equal(plain.export_structure(), cluttered.export_structure())
    lost = plain.update(np.empty((0, 3)), [0, 0, 0], 0)
    assert lost["state"] == "uncertain" and not lost["trusted"]


def test_tracking_loss_preserves_map_until_explicit_reset_and_respects_budget():
    tracker = PoseTracker(max_map_points=128)
    wall = structure()
    tracker.update(observe(wall, [0, 0, 0]), [0, 0, 0], 0)
    before = tracker.export_structure()
    assert len(before) == 128
    result = tracker.update(observe(structure(scale=2.), [0, 0, 0]), [0, 0, 0], 0)
    assert result["state"] == "uncertain" and not result["local_trusted"]
    np.testing.assert_array_equal(before, tracker.export_structure())
    tracker.reset()
    result = tracker.update(observe(structure(scale=2.), [0, 0, 0]), [9, 8, .2], 0)
    assert result["state"] == "unknown" and result["local_trusted"]
    assert not np.array_equal(before, tracker.export_structure())


def test_confirmed_partial_anchor_accepts_overlap_without_counting_new_structure():
    anchor = _sample(structure()[:, :2], 128)
    # A growing local map can observe a substantial new region while keeping
    # the established, geometrically constraining part of its old room in view.
    new = np.array([[x, y] for x in np.linspace(5, 9, 15) for y in (3., 5., 8.)])
    query = np.concatenate((anchor, new))
    support = _anchor_overlap(query, anchor, [0, 0, 0])
    assert support["accepted"] and support["query_coverage"] < .80
    assert support["residual_m"] == 0
    assert support["query_inliers"] == len(anchor)
    # This gate never searches/re-registers to explain incompatible points.
    assert not _anchor_overlap(query, anchor, [20, 20, .5])["accepted"]
    one_wall = np.column_stack((np.linspace(-2.8, 2.8, 32), np.full(32, -2.)))
    assert not _anchor_overlap(np.concatenate((one_wall, new)), anchor, [0, 0, 0])["accepted"]


def test_confirmed_room_tracks_partial_anchor_but_loses_one_wall_or_no_overlap():
    wall = structure()
    tracker = PoseTracker()
    saved = {"room": {"structure": wall, "localization_structure": wall}}
    tracker.update(observe(wall, [0, 0, 0]), [0, 0, 0], 0, saved)
    pose = np.array([.4, .1, .02])
    result = tracker.update(observe(wall, pose), pose, 0, saved)
    assert result["room_trusted"], result
    # New measured areas enter incrementally so local scan-to-map tracking
    # remains supported; only the frozen identity anchor stays incomplete.
    extra = np.array([[x, y, z] for x in np.linspace(5., 8., 40)
                      for y in (3., 5.) for z in (1.5, 1.9, 2.3)])
    for count in (60, 120, 180, len(extra)):
        expanded = np.concatenate((wall, extra[:count]))
        result = tracker.update(observe(expanded, pose), pose, 0, saved)
        assert result["room_trusted"] and result["local_trusted"], result
        assert result["anchor_support"]["accepted"]
    assert result["anchor_support"]["query_coverage"] < .80
    one_wall = wall[np.isclose(wall[:, 1], -2.)]
    result = tracker.update(observe(np.concatenate((one_wall, extra)), pose), pose, 0, saved)
    assert result["local_trusted"] and not result["room_trusted"] and result["room_id"] is None, result


def test_invalid_or_unbounded_inputs_are_refused():
    tracker = PoseTracker()
    with pytest.raises(ValueError):
        tracker.update(np.zeros((50001, 3)), [0, 0, 0], 0)
    with pytest.raises(ValueError):
        tracker.update(np.zeros((24, 3)), [math.nan, 0, 0], 0)
    with pytest.raises(ValueError):
        tracker.update(observe(structure(), [0, 0, 0]), [0, 0, 0], 0,
                       {str(i): {"structure": structure()} for i in range(9)})
