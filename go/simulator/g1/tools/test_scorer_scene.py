"""Actual MuJoCo desk/can changes and paired camera/LiDAR captures."""

import hashlib

import numpy as np
import pytest

from g1_sim.data_capture import encode
from tools.scorer_scene import (BEAMS, CAN_HEIGHT, CAN_RADIUS, DESK_DIRECTION,
                                ROOMS, SCENARIOS, SceneWorld)


def by_name(geometry):
    return {geom["name"]: geom for geom in geometry["geoms"]}


@pytest.mark.parametrize("room", ROOMS)
def test_clean_reference_is_owned_and_immutable_across_perturbations(room):
    with SceneWorld(room) as world:
        original = world.geometry()
        digest = hashlib.sha256(encode(original)).hexdigest()
        owned = world.geometry()
        owned["geoms"].clear()
        assert world.geometry()["geoms"]
        pose = [-2.5, -2.5, .4]
        baseline = world.capture(pose)
        altered = world.capture(pose, "combined", 123456789)
        restored = world.capture(pose)
        assert world.geometry() == original
        assert world.map_sha256 == digest == baseline["map_sha256"] == altered["map_sha256"]
        assert baseline["world_sha256"] == restored["world_sha256"] == digest
        assert altered["world_sha256"] != digest
        np.testing.assert_array_equal(baseline["ranges"], restored["ranges"])
        np.testing.assert_array_equal(baseline["rgb"], restored["rgb"])


def test_desk_has_legs_and_moves_exactly_without_changing_map():
    with SceneWorld() as world:
        clean = by_name(world.geometry())
        assert {f"desk_leg_{i}" for i in range(4)} <= clean.keys()
        assert clean["desktop"]["size_m"] == [.8, .45, .04]
        baseline = world.capture([-.5, .5, 0.])
        for scenario, distance in (("desk_5cm", .05), ("desk_15cm", .15), ("desk_30cm", .30)):
            sample = world.capture([-.5, .5, 0.], scenario)
            actual = by_name(sample["world_geometry"])
            for name in ("desktop", *(f"desk_leg_{i}" for i in range(4))):
                delta = np.array(actual[name]["world_from_geom"]["position_m"])-clean[name]["world_from_geom"]["position_m"]
                np.testing.assert_allclose(delta, [*DESK_DIRECTION*distance, 0.], atol=1e-12)
            assert sample["perturbation"]["desk_translation_distance_m"] == distance
            assert np.any(sample["full_ranges"] != baseline["full_ranges"])
            assert np.any(sample["rgb"] != baseline["rgb"])


def test_cans_are_real_cylinders_affecting_lidar_and_pixels():
    with SceneWorld() as world:
        baseline = world.capture([-.5, .5, 0.])
        one = world.capture([-.5, .5, 0.], "cans_1")
        five = world.capture([-.5, .5, 0.], "cans_5")
        assert baseline["can_hit_count"] == 0
        assert one["can_hit_count"] > 0
        assert one["selected_can_hit_count"] > 0
        assert np.any(one["rgb"] != baseline["rgb"])
        assert np.any(one["ranges"] != baseline["ranges"])
        assert np.any(five["rgb"] != one["rgb"])
        for sample, count in ((baseline, 0), (one, 1), (five, 5)):
            cans = [geom for geom in sample["world_geometry"]["geoms"] if geom["name"].startswith("can_")]
            assert len(cans) == sample["perturbation"]["can_count"] == count
            for geom in cans:
                assert geom["type"] == "cylinder"
                np.testing.assert_allclose(geom["size_m"][:2], [CAN_RADIUS, CAN_HEIGHT/2])
        supports = [can["support"] for can in five["perturbation"]["cans"]]
        assert supports.count("desktop") == 3 and supports.count("floor") == 2


def test_all_modalities_describe_one_snapshot_and_keep_buffers_owned():
    with SceneWorld() as world:
        sample = world.capture([-2., 0., .3], simulation_ns=123456789)
        assert sample["simulation_ns"] == sample["camera_simulation_ns"] == sample["lidar_simulation_ns"] == 123456789
        assert sample["host_clock"]["unix_ns"] > 0
        assert sample["rgb"].shape == (90, 160, 3) and sample["rgb"].dtype == np.uint8
        assert sample["ranges"].shape == (360,) and sample["full_ranges"].shape == (1800,)
        np.testing.assert_array_equal(sample["ranges"], sample["full_ranges"][BEAMS])
        np.testing.assert_allclose(np.linalg.norm(sample["full_xyz"], axis=1), sample["full_ranges"][sample["ray_indices"]])
        np.testing.assert_allclose(sample["world_from_body"]["position_m"], [-2., 0., 1.])
        np.testing.assert_allclose(sample["calibration"]["body_from_lidar"]["position_m"], [.1, 0., .1], atol=1e-12)
        owned_rgb, owned_ranges = sample["rgb"].copy(), sample["ranges"].copy()
        world.capture([-2., 1., -.2], "combined", 999999999)
        np.testing.assert_array_equal(sample["rgb"], owned_rgb)
        np.testing.assert_array_equal(sample["ranges"], owned_ranges)


def test_rooms_are_distinct_and_invalid_inputs_fail():
    with SceneWorld("room_a") as a, SceneWorld("room_b") as b:
        assert a.map_sha256 != b.map_sha256
        assert a.room_half_size != b.room_half_size
        assert "partition_wall" not in by_name(a.geometry())
        assert "partition_wall" in by_name(b.geometry())
        assert a.valid_pose([-2.5, -2.5]) and b.valid_pose([-2.5, -2.5])
        assert not a.valid_pose(a.desk_center)
        assert not b.valid_pose([.4, 1.9])
        assert not b.valid_pose([2.4, -2.0])
        for invalid in ([np.nan, 0.], [4., 0.], [0.]):
            assert not a.valid_pose(invalid)
        with pytest.raises(ValueError):
            a.capture([0., 0., 0.], "unknown")
        with pytest.raises(ValueError):
            a.capture([0., 0., 0.], simulation_ns=-1)
    with pytest.raises(RuntimeError):
        a.capture([0., 0., 0.])
    assert len(SCENARIOS) == 7
