"""Formation geometry must use estimates, map limits, and retained clearance."""
import copy
import math
from pathlib import Path
import sys

import numpy as np
import pytest

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from playground.formation import triangle_goals


def fixtures():
    blueprint = {'frame': 'test map', 'bounds': {'x': [-3.1, 3.1], 'y': [-2.25, 2.25]}, 'objects': []}
    robots = [{'id': 'left', 'kind': 'go2', 'position_m': [-2., -1., .34]},
              {'id': 'air', 'kind': 'drone', 'position_m': [0., -1., .0125]},
              {'id': 'right', 'kind': 'go2', 'position_m': [2.1, -1.1, .34]}]
    return blueprint, robots


def test_triangle_uses_measured_group_and_preserves_input():
    blueprint, robots = fixtures()
    before = copy.deepcopy((blueprint, robots))
    result = triangle_goals(blueprint, robots, 1.8)
    goals = np.array([result['goals'][r['id']] for r in robots])
    assert result['frame'] == 'test map'
    for i in range(3):
        for j in range(i):
            assert np.linalg.norm(goals[i]-goals[j]) == pytest.approx(1.8)
        assert abs(goals[i, 0]) <= 2.45 and abs(goals[i, 1]) <= 1.6
        if robots[i]['kind'] == 'go2':
            for j in range(3):
                if i != j:
                    assert np.linalg.norm(goals[i]-np.array(robots[j]['position_m'][:2])) >= 1.3
    assert (blueprint, robots) == before
    shifted_map, shifted_robots = copy.deepcopy((blueprint, robots))
    shifted_map['bounds']['x'] = [v+10 for v in blueprint['bounds']['x']]
    for robot in shifted_robots:
        robot['position_m'][0] += 10
    shifted = triangle_goals(shifted_map, shifted_robots, 1.8)
    for robot in robots:
        assert np.array(shifted['goals'][robot['id']]) == pytest.approx(np.array(result['goals'][robot['id']])+[10, 0])


def test_rotated_map_geometry_and_unselected_peers_exclude_destinations():
    blueprint, robots = fixtures()
    blueprint['bounds'] = {'x': [-5, 5], 'y': [-4, 4]}
    box = {'position': [0., .5, .5], 'half_size': [.25, 1.1, .5], 'yaw': math.pi/4}
    blueprint['objects'] = [box]
    outsider = [1.5, 1.5, .34]
    result = triangle_goals(blueprint, robots, 1.8, [outsider])
    c, s = math.cos(box['yaw']), math.sin(box['yaw'])
    for goal in result['goals'].values():
        local = (np.array(goal)-box['position'][:2])@np.array([[c, -s], [s, c]])
        assert np.any(np.abs(local) >= np.array(box['half_size'][:2])+.65)
        assert np.linalg.norm(np.array(goal)-outsider[:2]) >= 1.5


@pytest.mark.parametrize('spacing', [1., 1.49, 3.01, float('nan'), float('inf'), True])
def test_infeasible_spacing_is_explicit_not_silently_widened(spacing):
    blueprint, robots = fixtures()
    with pytest.raises(ValueError, match='1.5..3 metres'):
        triangle_goals(blueprint, robots, spacing)


def test_no_space_and_unknown_positions_do_not_produce_targets():
    blueprint, robots = fixtures()
    blueprint['bounds'] = {'x': [-.5, .5], 'y': [-.5, .5]}
    with pytest.raises(ValueError, match='no clear triangle'):
        triangle_goals(blueprint, robots, 1.8)
    blueprint, robots = fixtures()
    robots[0]['position_m'][0] = float('nan')
    with pytest.raises(ValueError, match='finite measured'):
        triangle_goals(blueprint, robots, 1.8)


def test_multiple_drones_cannot_bypass_serial_flight_limit():
    blueprint, robots = fixtures()
    robots[0]['kind'] = 'drone'
    with pytest.raises(ValueError, match='at most one drone'):
        triangle_goals(blueprint, robots, 1.8)
