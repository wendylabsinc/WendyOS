import math

import numpy as np
import pytest

from g1_route import (LIDAR_CLEARANCE_M, SITE_CLEARANCE_M, LiveGrid, available_points, clear_site_segment, destination_spans,
                      floor_plan_path, preview_path, route_mask)
from navigation import NavigationRefused
from site_route import N, ORIGIN, cell_of

# Inside the site margin, outside the LiDAR margin.
BETWEEN_MARGINS = (.6, 0.)


def test_available_points_check_the_whole_leg_and_floor_plan_preview_is_read_only():
    floor = np.ones((N, N), dtype=bool)
    start, goal = np.zeros(2), np.array([2., 0.])
    odds = np.full((N, N), -1.)
    odds[cell_of((.65, 0.))] = 3.
    live = LiveGrid(np.full(2, ORIGIN), odds)
    points = available_points(floor, floor, start, np.eye(2), np.zeros(2), live)
    assert points and any(x < 0 for x, _ in points)
    assert all(.45 <= math.dist(start, point) <= 1. and live.clear(start, np.asarray(point)) for point in points)
    assert not live.clear(start, goal)
    path = floor_plan_path(floor, route_mask(floor, LIDAR_CLEARANCE_M), start, goal)
    assert path[0] == start.tolist() and path[-1] == goal.tolist()


def test_room_destinations_extend_beyond_the_next_step_and_respect_walls():
    traversable = np.zeros((N, N), dtype=bool)
    left, low = cell_of((-2., -2.))
    right, high = cell_of((7., 2.))
    wall, _ = cell_of((4., 0.))
    traversable[left:right, low:high] = True
    traversable[wall, :] = False
    rows = destination_spans(traversable, [[.7, 0.]])
    assert any(x0 < 3.5 < x1 for x0, _, x1 in rows)
    assert all(x1 < 4.1 for _, _, x1 in rows)


def test_room_destination_can_start_with_a_checked_step_off_the_direct_route():
    floor = np.ones((N, N), dtype=bool)
    # The floor ahead is still unseen. Behind the G1 enough floor is known for a first step.
    start, goal = np.zeros(2), np.array([3.5, 0.])
    odds = np.zeros((N, N))
    east, _ = cell_of((.49, 0.))
    odds[:east + 1, :] = -1.
    live = LiveGrid(np.full(2, ORIGIN), odds)
    path, first, reason = preview_path(floor, route_mask(floor), start, goal, np.eye(2), np.zeros(2), live)
    assert reason is None and path[-1] == goal.tolist()
    assert first[0] < .2 and not live.clear(start, np.array([.45, 0.]))
    assert live.clear(start, np.asarray(first))


def test_shared_grid_search_routes_around_furniture_and_bounds_the_next_leg():
    floor = np.ones((N, N), dtype=bool)
    x, low = cell_of((1.5, -1.0))
    _, high = cell_of((1.5, 1.0))
    floor[x, low:high + 1] = False
    start, goal = np.array([0., 0.]), np.array([3.5, 0.])
    rot, offset = np.eye(2), np.zeros(2)
    live = LiveGrid(np.full(2, ORIGIN), np.full((N, N), -1.))
    assert not clear_site_segment(floor, start, goal)

    path, next_point, reason = preview_path(floor, route_mask(floor), start, goal, rot, offset, live)

    assert reason is None
    assert path[0] == start.tolist() and path[-1] == goal.tolist()
    assert max(abs(y) for _, y in path) >= 1. + SITE_CLEARANCE_M   # round the wall's end with the site margin
    assert .45 <= math.dist(start, next_point) <= 1.
    assert clear_site_segment(floor, start, np.array(next_point))


def test_preview_never_offers_a_leg_on_unseen_live_floor():
    floor = np.ones((N, N), dtype=bool)
    start, goal = np.array([0., 0.]), np.array([3.5, 0.])
    live = LiveGrid(np.full(2, ORIGIN), np.zeros((N, N)))

    path, next_point, reason = preview_path(floor, route_mask(floor), start, goal, np.eye(2), np.zeros(2), live)

    assert path[-1] == goal.tolist()
    assert next_point is None
    assert reason == "g1_next_leg_unverified"


def test_g1_can_leave_the_extra_start_margin_on_live_clear_floor():
    floor = np.ones((N, N), dtype=bool)
    floor[cell_of(BETWEEN_MARGINS)] = False
    start, goal = np.zeros(2), np.array([-2., 0.])
    live = LiveGrid(np.full(2, ORIGIN), np.full((N, N), -1.))
    assert not clear_site_segment(floor, start, start)

    path, next_point, reason = preview_path(floor, route_mask(floor), start, goal, np.eye(2), np.zeros(2), live)

    assert reason is None
    assert .45 <= math.dist(start, next_point) <= 1.
    assert next_point[0] < 0 and path[1] == next_point
    assert clear_site_segment(floor, np.array(next_point), np.array(next_point))


@pytest.mark.parametrize(("obstacle", "log_odds"), [((.2, 0.), -1.), (BETWEEN_MARGINS, 0.)])
def test_g1_recovery_requires_body_clearance_and_observed_free_floor(obstacle, log_odds):
    floor = np.ones((N, N), dtype=bool)
    floor[cell_of(obstacle)] = False
    live = LiveGrid(np.full(2, ORIGIN), np.full((N, N), log_odds))
    with pytest.raises(NavigationRefused, match="g1_next_leg_unverified"):
        preview_path(floor, route_mask(floor), np.zeros(2), np.array([-2., 0.]), np.eye(2), np.zeros(2), live)


def test_live_lidar_can_confirm_a_destination_inside_the_imported_furniture_margin():
    fixed = np.ones((N, N), dtype=bool)
    floor = fixed.copy()
    floor[cell_of((1.6, .48))] = False
    start, goal = np.zeros(2), np.array([1.6, 0.])
    live = LiveGrid(np.full(2, ORIGIN), np.full((N, N), -1.))
    assert not clear_site_segment(floor, goal, goal)

    path, next_point, reason = preview_path(
        floor, route_mask(floor), start, goal, np.eye(2), np.zeros(2), live,
        fixed_floor=fixed, fixed_safe_floor=route_mask(fixed))

    assert reason is None and path[-1] == goal.tolist()
    assert .45 <= math.dist(start, next_point) <= 1.


@pytest.mark.parametrize("near_wall", [False, True])
def test_furniture_override_requires_observed_free_floor_and_keeps_walls(near_wall):
    fixed = np.ones((N, N), dtype=bool)
    furniture = cell_of((1.6, .48))
    if near_wall:
        fixed[furniture] = False
    floor = fixed.copy()
    floor[furniture] = False
    live = LiveGrid(np.full(2, ORIGIN), np.full((N, N), -1. if near_wall else 0.))
    expected = "g1_goal_clearance" if near_wall else "g1_next_leg_unverified"

    with pytest.raises(NavigationRefused, match=expected):
        preview_path(floor, route_mask(floor), np.zeros(2), np.array([1.6, 0.]),
                     np.eye(2), np.zeros(2), live, fixed_floor=fixed,
                     fixed_safe_floor=route_mask(fixed))
