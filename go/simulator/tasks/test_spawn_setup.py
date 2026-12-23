"""Fixture selection and retry boundaries without running robot motion."""

import copy
import math
import random
import threading
import unittest
from types import SimpleNamespace
from unittest.mock import patch

import localize_episode
from spawn_setup import candidates, rectangle_clear

PROFILE = {"half_length": 0.35, "half_width": 0.35, "body_top": 1.4}


def floor_rectangle(left, bottom, right, top):
    a, b, c, d = (left, bottom), (right, bottom), (right, top), (left, top)
    return [[a, b, c], [a, c, d]]


def room(cells=None, boxes=None, floors=None):
    return {
        "cells": cells if cells is not None else [[0, 0], [10, 0]],
        "step": 0.2,
        "boxes": boxes if boxes is not None else [],
        "floors": floors if floors is not None else floor_rectangle(-5, -5, 5, 5),
    }


def box(x=0.0, y=0.0, z=0.75, size=(0.2, 0.4, 0.75), yaw=0.0):
    return {"x": x, "y": y, "z": z, "size": list(size), "a": yaw}


class SpawnGeometryTests(unittest.TestCase):
    def test_seed_reproduces_candidates_without_mutating_room(self):
        scene = room()
        before = copy.deepcopy(scene)
        for strategy in ("stationary", "scan", "viewpoints", "explore"):
            with self.subTest(strategy=strategy):
                self.assertEqual(
                    candidates(scene, strategy, 19, PROFILE),
                    candidates(scene, strategy, 19, PROFILE),
                )
        self.assertEqual(scene, before)

    def test_localization_evidence_does_not_affect_fixture_selection(self):
        scene = room()
        expected = candidates(scene, "explore", 19, PROFILE)
        scene.update(
            confidence=1.0,
            estimate=[99, 99, math.pi],
            fits=[{"selected": True, "pose": [99, 99]}],
        )
        self.assertEqual(candidates(scene, "explore", 19, PROFILE), expected)

    def test_rotated_obstacle_removes_colliding_candidate(self):
        scene = room(boxes=[box(yaw=math.pi / 4)])
        result = candidates(scene, "explore", 19, PROFILE)
        self.assertEqual([p["cell"] for p in result], [[10, 0]])
        self.assertFalse(rectangle_clear(scene, 0, 0, 0, 0.35, 0.35, 1.4))

    def test_floor_hole_removes_candidate_even_when_corners_have_floor(self):
        floors = (
            floor_rectangle(-5, -5, -0.15, 5)
            + floor_rectangle(0.15, -5, 5, 5)
            + floor_rectangle(-0.15, -5, 0.15, -0.15)
            + floor_rectangle(-0.15, 0.15, 0.15, 5)
        )
        scene = room(floors=floors)
        self.assertFalse(rectangle_clear(scene, 0, 0, 0, 0.35, 0.35, 1.4))
        self.assertEqual(
            [p["cell"] for p in candidates(scene, "scan", 19, PROFILE)],
            [[10, 0]],
        )

    def test_no_candidate_is_returned_over_missing_floor(self):
        with self.assertRaisesRegex(ValueError, "no automatic starting pose"):
            candidates(room(floors=[]), "scan", 1, PROFILE)

    def test_body_height_filters_floor_and_overhead_geometry(self):
        scene = room(
            boxes=[box(z=-0.1, size=(2, 2, 0.1)), box(z=2.0, size=(2, 2, 0.2))]
        )
        self.assertTrue(rectangle_clear(scene, 0, 0, 0, 0.35, 0.35, 1.4))
        scene["boxes"].append(box(z=1.3, size=(2, 2, 0.2)))
        self.assertFalse(rectangle_clear(scene, 0, 0, 0, 0.35, 0.35, 1.4))

    def test_selected_exploration_heading_keeps_forward_horizon_clear(self):
        scene = room(cells=[[0, 0]], boxes=[box(x=1.2, size=(0.2, 0.5, 0.75))])
        for seed in (1, 2, 19):
            with self.subTest(seed=seed):
                pose = candidates(scene, "explore", seed, PROFILE)[0]
                angle = math.radians(pose["heading_deg"])
                # The obstacle is one metre ahead. A forward-facing 0.8 m
                # movement plus the body would collide with it.
                self.assertLess(math.cos(angle), 0.5)


class SpawnOptionsTests(unittest.TestCase):
    def test_manual_pose_is_preserved_and_never_automatically_reselected(self):
        data = {
            "placement": "manual",
            "cell": [10, 0],
            "heading_deg": -73.25,
            "seed": 8,
            "backend": "native",
            "strategy": "explore",
        }
        with patch("spawn_setup.candidates", side_effect=AssertionError("auto called")):
            result = localize_episode.options(room(), data)
        self.assertEqual(result["cell"], data["cell"])
        self.assertEqual(result["heading_deg"], data["heading_deg"])
        self.assertIsNone(result["spawn_candidates"])

    def test_explicit_cell_defaults_to_manual_placement(self):
        result = localize_episode.options(room(), {"cell": [0, 0], "heading_deg": 31})
        self.assertEqual(result["placement"], "manual")
        self.assertEqual(result["heading_deg"], 31)

    def test_seeded_random_preserves_the_original_sampling_order(self):
        scene = room()
        rng = random.Random(30)
        expected = rng.choice(scene["cells"]), rng.uniform(-180, 180)
        with patch("spawn_setup.candidates", side_effect=AssertionError("auto called")):
            result = localize_episode.options(
                scene, {"placement": "random", "seed": 30}
            )
        self.assertEqual((result["cell"], result["heading_deg"]), expected)
        self.assertIsNone(result["spawn_candidates"])

    def test_random_mode_honors_an_explicit_pose(self):
        result = localize_episode.options(
            room(),
            {"placement": "random", "seed": 30, "cell": [0, 0], "heading_deg": 180},
        )
        self.assertEqual((result["cell"], result["heading_deg"]), ([0, 0], 180))


class SpawnRetryTests(unittest.TestCase):
    def setUp(self):
        self.bench = SimpleNamespace(cancel=threading.Event())
        self.record = {}
        self.config = {
            "strategy": "stationary",
            "placement": "auto",
            "cell": [0, 0],
            "heading_deg": 0,
            "spawn_candidates": [
                {"cell": [0, 0], "heading_deg": 0},
                {"cell": [10, 0], "heading_deg": 75},
            ],
        }

    def test_readiness_failure_can_try_the_next_fixture(self):
        with patch(
            "localize_episode.run_placed",
            side_effect=[
                localize_episode.PreparationError("No observed floor"),
                {"success": True},
            ],
        ) as run:
            result = localize_episode.run(self.bench, self.record, self.config)
        self.assertEqual(result, {"success": True})
        self.assertEqual(run.call_count, 2)
        self.assertEqual(run.call_args.args[2]["cell"], [10, 0])
        self.assertEqual(
            self.record["preparation"]["attempts"][0]["reason"], "No observed floor"
        )

    def test_manual_failure_never_uses_even_supplied_fallback_candidates(self):
        self.config["placement"] = "manual"
        with patch("localize_episode.run_placed", side_effect=localize_episode.PreparationError("No observed floor")) as run:
            with self.assertRaisesRegex(localize_episode.PreparationError, "requested starting pose"):
                localize_episode.run(self.bench, self.record, self.config)
        self.assertEqual(run.call_count, 1)
        self.assertEqual(run.call_args.args[2]["cell"], [0, 0])
        self.assertEqual(self.record["failure_kind"], "setup_failed")
        self.assertEqual(self.record["preparation"]["status"], "setup_invalid")
        self.assertFalse(self.record["preparation"]["ready"])

    def test_stop_before_start_never_arms_a_fixture(self):
        self.bench.cancel.set()
        with (
            patch("localize_episode.run_placed") as run,
            self.assertRaisesRegex(ValueError, "stopped"),
        ):
            localize_episode.run(self.bench, self.record, self.config)
        run.assert_not_called()

    def test_stop_during_failed_preparation_cannot_retry(self):
        def stopped(*args):
            self.bench.cancel.set()
            raise localize_episode.PreparationError("No observed floor")

        with (
            patch("localize_episode.run_placed", side_effect=stopped) as run,
            self.assertRaisesRegex(ValueError, "stopped"),
        ):
            localize_episode.run(self.bench, self.record, self.config)
        self.assertEqual(run.call_count, 1)

    def test_localization_or_motion_failure_cannot_select_an_easier_fixture(self):
        with (
            patch(
                "localize_episode.run_placed",
                side_effect=ValueError("Motion limit reached"),
            ) as run,
            self.assertRaisesRegex(ValueError, "Motion limit reached"),
        ):
            localize_episode.run(self.bench, self.record, self.config)
        self.assertEqual(run.call_count, 1)


if __name__ == "__main__":
    unittest.main()
